package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubTxService struct {
	getFn          func(ctx context.Context, id string) (*monarch.TransactionDetails, error)
	getSplitsFn    func(ctx context.Context, id string) ([]*monarch.TransactionSplit, error)
	updateFn       func(ctx context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error)
	updateSplitsFn func(ctx context.Context, id string, splits []*monarch.TransactionSplit) error
	queryFn        func(ctx context.Context, start, end time.Time, offset, limit int) (*monarch.TransactionList, error)
	categories     monarch.TransactionCategoryService
}

func (s *stubTxService) Query() monarch.TransactionQueryBuilder {
	return &stubQueryBuilder{queryFn: s.queryFn}
}

func (s *stubTxService) Get(ctx context.Context, id string) (*monarch.TransactionDetails, error) {
	if s.getFn != nil {
		return s.getFn(ctx, id)
	}
	return &monarch.TransactionDetails{Transaction: &monarch.Transaction{ID: id}}, nil
}

func (s *stubTxService) Create(context.Context, *monarch.CreateTransactionParams) (*monarch.Transaction, error) {
	return nil, nil
}

func (s *stubTxService) Update(ctx context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	if s.updateFn != nil {
		return s.updateFn(ctx, id, params)
	}
	return &monarch.Transaction{ID: id}, nil
}

func (s *stubTxService) Delete(context.Context, string) error { return nil }

func (s *stubTxService) GetSummary(context.Context) (*monarch.TransactionSummary, error) {
	return nil, nil
}

func (s *stubTxService) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if s.getSplitsFn != nil {
		return s.getSplitsFn(ctx, id)
	}
	return nil, nil
}

func (s *stubTxService) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	if s.updateSplitsFn != nil {
		return s.updateSplitsFn(ctx, id, splits)
	}
	return nil
}

func (s *stubTxService) Categories() monarch.TransactionCategoryService {
	return s.categories
}

type stubQueryBuilder struct {
	start, end time.Time
	limit      int
	offset     int
	queryFn    func(ctx context.Context, start, end time.Time, offset, limit int) (*monarch.TransactionList, error)
}

func (b *stubQueryBuilder) Between(start, end time.Time) monarch.TransactionQueryBuilder {
	b.start, b.end = start, end
	return b
}
func (b *stubQueryBuilder) WithAccounts(...string) monarch.TransactionQueryBuilder   { return b }
func (b *stubQueryBuilder) WithCategories(...string) monarch.TransactionQueryBuilder { return b }
func (b *stubQueryBuilder) WithTags(...string) monarch.TransactionQueryBuilder       { return b }
func (b *stubQueryBuilder) WithMinAmount(float64) monarch.TransactionQueryBuilder    { return b }
func (b *stubQueryBuilder) WithMaxAmount(float64) monarch.TransactionQueryBuilder    { return b }
func (b *stubQueryBuilder) Search(string) monarch.TransactionQueryBuilder            { return b }
func (b *stubQueryBuilder) Limit(limit int) monarch.TransactionQueryBuilder {
	b.limit = limit
	return b
}
func (b *stubQueryBuilder) Offset(offset int) monarch.TransactionQueryBuilder {
	b.offset = offset
	return b
}
func (b *stubQueryBuilder) Stream(context.Context) (<-chan *monarch.Transaction, <-chan error) {
	return nil, nil
}
func (b *stubQueryBuilder) Execute(ctx context.Context) (*monarch.TransactionList, error) {
	if b.queryFn != nil {
		return b.queryFn(ctx, b.start, b.end, b.offset, b.limit)
	}
	return &monarch.TransactionList{}, nil
}

type stubCatService struct {
	listFn func(ctx context.Context) ([]*monarch.TransactionCategory, error)
}

func (s *stubCatService) List(ctx context.Context) ([]*monarch.TransactionCategory, error) {
	if s.listFn != nil {
		return s.listFn(ctx)
	}
	return nil, nil
}
func (s *stubCatService) Create(context.Context, *monarch.CreateCategoryParams) (*monarch.TransactionCategory, error) {
	return nil, nil
}
func (s *stubCatService) Delete(context.Context, string) error            { return nil }
func (s *stubCatService) DeleteMultiple(context.Context, ...string) error { return nil }
func (s *stubCatService) GetGroups(context.Context) ([]*monarch.CategoryGroup, error) {
	return nil, nil
}

type stubTagService struct {
	listFn   func(ctx context.Context) ([]*monarch.Tag, error)
	createFn func(ctx context.Context, name, color string) (*monarch.Tag, error)
	setFn    func(ctx context.Context, id string, tagIDs ...string) error
}

func (s *stubTagService) List(ctx context.Context) ([]*monarch.Tag, error) {
	if s.listFn != nil {
		return s.listFn(ctx)
	}
	return nil, nil
}
func (s *stubTagService) Create(ctx context.Context, name, color string) (*monarch.Tag, error) {
	if s.createFn != nil {
		return s.createFn(ctx, name, color)
	}
	return &monarch.Tag{ID: "tag-new", Name: name, Color: color}, nil
}
func (s *stubTagService) SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error {
	if s.setFn != nil {
		return s.setFn(ctx, id, tagIDs...)
	}
	return nil
}

type stubHouseholdService struct {
	getFn func(ctx context.Context) (*monarch.Household, error)
}

func (s *stubHouseholdService) Get(ctx context.Context) (*monarch.Household, error) {
	if s.getFn != nil {
		return s.getFn(ctx)
	}
	return &monarch.Household{ID: "hh-1"}, nil
}

func TestIsRetryableMonarchError(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{
			name: "nil error",
			ctx:  context.Background(),
			err:  nil,
			want: false,
		},
		{
			name: "nil context with retryable error",
			ctx:  nil,
			err:  monarch.ErrServerError,
			want: true,
		},
		{
			name: "caller canceled",
			ctx:  canceledCtx,
			err:  monarch.ErrServerError,
			want: false,
		},
		{
			name: "caller deadline exceeded",
			ctx:  expiredCtx,
			err:  monarch.ErrServerError,
			want: false,
		},
		{
			name: "canceled error",
			ctx:  context.Background(),
			err:  context.Canceled,
			want: false,
		},
		{
			name: "Monarch server error",
			ctx:  context.Background(),
			err:  monarch.ErrServerError,
			want: true,
		},
		{
			name: "Monarch rate limited error",
			ctx:  context.Background(),
			err:  monarch.ErrRateLimited,
			want: true,
		},
		{
			name: "Monarch timeout error",
			ctx:  context.Background(),
			err:  monarch.ErrTimeout,
			want: true,
		},
		{
			name: "Monarch 503 status error",
			ctx:  context.Background(),
			err:  &monarch.Error{Code: "SERVER_ERROR", StatusCode: 503},
			want: true,
		},
		{
			name: "Monarch 429 status error",
			ctx:  context.Background(),
			err:  &monarch.Error{Code: "RATE_LIMITED", StatusCode: 429},
			want: true,
		},
		{
			name: "network timeout",
			ctx:  context.Background(),
			err: &url.Error{
				Op:  "Post",
				URL: "https://api.monarch.com/graphql",
				Err: context.DeadlineExceeded,
			},
			want: true,
		},
		{
			name: "Monarch 400 validation error",
			ctx:  context.Background(),
			err:  &monarch.Error{Code: "INVALID_REQUEST", StatusCode: 400, Message: "invalid category"},
			want: false,
		},
		{
			name: "Monarch not found",
			ctx:  context.Background(),
			err:  monarch.ErrNotFound,
			want: false,
		},
		{
			name: "Monarch auth error",
			ctx:  context.Background(),
			err:  monarch.ErrNotAuthenticated,
			want: false,
		},
		{
			name: "permanent error",
			ctx:  context.Background(),
			err:  errors.New("invalid category"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsRetryableMonarchError(tt.ctx, tt.err))
		})
	}
}

func TestMonarchAdapter_SetTransactionTagsWirePayload(t *testing.T) {
	type capturedInput struct {
		TransactionID string          `json:"transactionId"`
		TagIDs        json.RawMessage `json:"tagIds"`
	}
	var captured []capturedInput

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			http.Error(w, "read request body failed", http.StatusBadRequest)
			return
		}
		var gqlReq struct {
			Variables struct {
				Input capturedInput `json:"input"`
			} `json:"variables"`
		}
		if !assert.NoError(t, json.Unmarshal(body, &gqlReq)) {
			http.Error(w, "decode request body failed", http.StatusBadRequest)
			return
		}
		captured = append(captured, gqlReq.Variables.Input)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"setTransactionTags":{"transaction":{"id":"txn-1","tags":[]},"errors":[]}}}`))
	}))
	defer srv.Close()

	mClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Cookie:     "sessionid=test-session; csrftoken=test-csrf",
	})
	require.NoError(t, err)

	var auditEvents []MonarchCallEvent
	adapter := NewMonarchAdapter(mClient, MonarchAdapterOptions{
		OnCall: func(_ context.Context, event MonarchCallEvent) {
			auditEvents = append(auditEvents, event)
		},
	})

	ctx := context.Background()
	require.NoError(t, adapter.SetTransactionTags(ctx, "txn-1"))
	require.NoError(t, adapter.SetTransactionTags(ctx, "txn-2", ([]string)(nil)...))
	require.NoError(t, adapter.SetTransactionTags(ctx, "txn-3", []string{}...))
	require.NoError(t, adapter.SetTransactionTags(ctx, "txn-4", "tag-a", "tag-b"))

	require.Len(t, captured, 4)
	assert.Equal(t, "txn-1", captured[0].TransactionID)
	assert.Equal(t, "[]", string(captured[0].TagIDs), "omitted variadic tagIDs must serialize as [], not null")
	assert.Equal(t, "txn-2", captured[1].TransactionID)
	assert.Equal(t, "[]", string(captured[1].TagIDs), "nil tagIDs slice must serialize as [], not null")
	assert.Equal(t, "txn-3", captured[2].TransactionID)
	assert.Equal(t, "[]", string(captured[2].TagIDs))
	assert.Equal(t, "txn-4", captured[3].TransactionID)
	assert.Equal(t, `["tag-a","tag-b"]`, string(captured[3].TagIDs))

	// Audit intent payload for nil tagIDs must also encode tagIds as [].
	require.GreaterOrEqual(t, len(auditEvents), 2)
	assert.Equal(t, MonarchCallPhaseIntent, auditEvents[0].Phase)
	rawAuditReq, err := json.Marshal(auditEvents[0].Request)
	require.NoError(t, err)
	assert.JSONEq(t, `{"tagIds":[]}`, string(rawAuditReq))
}

func TestMonarchAdapter_NilGuardsAndOptionalServices(t *testing.T) {
	ctx := context.Background()
	var events int
	onCall := func(context.Context, MonarchCallEvent) { events++ }

	adapters := map[string]*MonarchAdapter{
		"nil adapter":    nil,
		"nil client":     NewMonarchAdapter(nil, MonarchAdapterOptions{OnCall: onCall}),
		"empty client":   NewMonarchAdapter(&monarch.Client{}, MonarchAdapterOptions{OnCall: onCall}),
		"nil categories": NewMonarchAdapter(&monarch.Client{Transactions: &stubTxService{}}, MonarchAdapterOptions{OnCall: onCall}),
	}

	for name, adapter := range adapters {
		t.Run(name, func(t *testing.T) {
			events = 0
			if name != "nil categories" {
				_, err := adapter.GetTransaction(ctx, "txn-1")
				require.Error(t, err)
				_, err = adapter.GetSplits(ctx, "txn-1")
				require.Error(t, err)
				require.Error(t, adapter.UpdateTransaction(ctx, "txn-1", &monarch.UpdateTransactionParams{}))
				require.Error(t, adapter.UpdateSplits(ctx, "txn-1", nil))
				_, err = adapter.QueryTransactions(ctx, time.Now().Add(-time.Hour), time.Now())
				require.Error(t, err)
			}
			_, err := adapter.ListCategories(ctx)
			require.Error(t, err)
			_, err = adapter.ListTags(ctx)
			require.Error(t, err)
			_, err = adapter.CreateTag(ctx, "itemized", "")
			require.Error(t, err)
			_, err = adapter.GetHousehold(ctx)
			require.Error(t, err)

			// SetTransactionTags treats Tags as optional and returns nil.
			require.NoError(t, adapter.SetTransactionTags(ctx, "txn-1", "tag-1"))
			assert.Zero(t, events, "nil-service early returns must not emit audit events")
		})
	}
}

func TestMonarchAdapter_DefaultPolicyDoesNotRetry(t *testing.T) {
	retryableErr := monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 502 (Bad Gateway)")
	counts := map[string]int{}

	txSvc := &stubTxService{
		getFn: func(context.Context, string) (*monarch.TransactionDetails, error) {
			counts["get"]++
			return nil, retryableErr
		},
		getSplitsFn: func(context.Context, string) ([]*monarch.TransactionSplit, error) {
			counts["get_splits"]++
			return nil, retryableErr
		},
		updateFn: func(context.Context, string, *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
			counts["update"]++
			return nil, retryableErr
		},
		updateSplitsFn: func(context.Context, string, []*monarch.TransactionSplit) error {
			counts["update_splits"]++
			return retryableErr
		},
		queryFn: func(context.Context, time.Time, time.Time, int, int) (*monarch.TransactionList, error) {
			counts["query"]++
			return nil, retryableErr
		},
		categories: &stubCatService{
			listFn: func(context.Context) ([]*monarch.TransactionCategory, error) {
				counts["categories"]++
				return nil, retryableErr
			},
		},
	}
	tagSvc := &stubTagService{
		listFn: func(context.Context) ([]*monarch.Tag, error) {
			counts["list_tags"]++
			return nil, retryableErr
		},
		createFn: func(context.Context, string, string) (*monarch.Tag, error) {
			counts["create_tag"]++
			return nil, retryableErr
		},
		setFn: func(context.Context, string, ...string) error {
			counts["set_tags"]++
			return retryableErr
		},
	}
	hhSvc := &stubHouseholdService{
		getFn: func(context.Context) (*monarch.Household, error) {
			counts["household"]++
			return nil, retryableErr
		},
	}

	adapter := NewMonarchAdapter(&monarch.Client{
		Transactions: txSvc,
		Tags:         tagSvc,
		Household:    hhSvc,
	}, MonarchAdapterOptions{})

	ctx := context.Background()
	_, err := adapter.GetTransaction(ctx, "txn-1")
	require.ErrorIs(t, err, monarch.ErrServerError)
	_, err = adapter.GetSplits(ctx, "txn-1")
	require.ErrorIs(t, err, monarch.ErrServerError)
	require.ErrorIs(t, adapter.UpdateTransaction(ctx, "txn-1", &monarch.UpdateTransactionParams{}), monarch.ErrServerError)
	require.ErrorIs(t, adapter.UpdateSplits(ctx, "txn-1", nil), monarch.ErrServerError)
	require.ErrorIs(t, adapter.SetTransactionTags(ctx, "txn-1", "t1"), monarch.ErrServerError)
	_, err = adapter.ListTags(ctx)
	require.ErrorIs(t, err, monarch.ErrServerError)
	_, err = adapter.CreateTag(ctx, "itemized", "")
	require.ErrorIs(t, err, monarch.ErrServerError)
	_, err = adapter.GetHousehold(ctx)
	require.ErrorIs(t, err, monarch.ErrServerError)
	_, err = adapter.QueryTransactions(ctx, time.Now().Add(-time.Hour), time.Now())
	require.ErrorIs(t, err, monarch.ErrServerError)
	_, err = adapter.ListCategories(ctx)
	require.ErrorIs(t, err, monarch.ErrServerError)

	for op, got := range counts {
		assert.Equal(t, 1, got, "default policy must execute %s once without retrying", op)
	}
}

func TestMonarchAdapter_BoundedRetriesAndNonRetryableErrors(t *testing.T) {
	retryableErr := monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 502 (Bad Gateway)")
	permanentErr := monarch.NewError("INVALID_REQUEST", "invalid request")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	t.Run("bounded retry succeeds on final allowed attempt and stops at cap", func(t *testing.T) {
		updateCalls := 0
		setTagCalls := 0
		listTagCalls := 0
		createTagCalls := 0
		var createdColors []string
		hhCalls := 0
		updateSplitsCalls := 0
		getTxCalls := 0
		getSplitsCalls := 0

		adapter := NewMonarchAdapter(&monarch.Client{
			Transactions: &stubTxService{
				updateFn: func(context.Context, string, *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
					updateCalls++
					if updateCalls < 3 {
						return nil, retryableErr
					}
					return &monarch.Transaction{ID: "txn-1"}, nil
				},
				updateSplitsFn: func(context.Context, string, []*monarch.TransactionSplit) error {
					updateSplitsCalls++
					return retryableErr
				},
				getFn: func(context.Context, string) (*monarch.TransactionDetails, error) {
					getTxCalls++
					return nil, retryableErr
				},
				getSplitsFn: func(context.Context, string) ([]*monarch.TransactionSplit, error) {
					getSplitsCalls++
					return nil, retryableErr
				},
			},
			Tags: &stubTagService{
				setFn: func(context.Context, string, ...string) error {
					setTagCalls++
					return retryableErr
				},
				listFn: func(context.Context) ([]*monarch.Tag, error) {
					listTagCalls++
					if listTagCalls == 1 {
						return nil, retryableErr
					}
					return []*monarch.Tag{{ID: "t1", Name: "itemized"}}, nil
				},
				createFn: func(_ context.Context, name, color string) (*monarch.Tag, error) {
					createTagCalls++
					createdColors = append(createdColors, color)
					if createTagCalls == 1 {
						return nil, retryableErr
					}
					return &monarch.Tag{ID: "t-created", Name: name, Color: color}, nil
				},
			},
			Household: &stubHouseholdService{
				getFn: func(context.Context) (*monarch.Household, error) {
					hhCalls++
					if hhCalls == 1 {
						return nil, retryableErr
					}
					return &monarch.Household{ID: "hh-1", Name: "Home"}, nil
				},
			},
		}, MonarchAdapterOptions{
			Logger: logger,
			RetryPolicy: MonarchRetryPolicy{
				UpdateTransaction:  3,
				SetTransactionTags: 2,
				ListTags:           2,
				CreateTag:          2,
				GetHousehold:       2,
			},
		})

		ctx := context.Background()
		require.NoError(t, adapter.UpdateTransaction(ctx, "txn-1", &monarch.UpdateTransactionParams{}))
		assert.Equal(t, 3, updateCalls)

		require.ErrorIs(t, adapter.SetTransactionTags(ctx, "txn-1", "t1"), monarch.ErrServerError)
		assert.Equal(t, 2, setTagCalls, "must stop after configured max attempts")

		tags, err := adapter.ListTags(ctx)
		require.NoError(t, err)
		require.Len(t, tags, 1)
		assert.Equal(t, 2, listTagCalls)

		created, err := adapter.CreateTag(ctx, "itemized", "")
		require.NoError(t, err)
		assert.Equal(t, config.DefaultSyncTagColor, created.Color)
		assert.Equal(t, []string{config.DefaultSyncTagColor, config.DefaultSyncTagColor}, createdColors)
		assert.Equal(t, 2, createTagCalls)

		hh, err := adapter.GetHousehold(ctx)
		require.NoError(t, err)
		assert.Equal(t, "hh-1", hh.ID)
		assert.Equal(t, 2, hhCalls)

		// Non-retryable operations remain strictly single-attempt even when retries are configured.
		require.ErrorIs(t, adapter.UpdateSplits(ctx, "txn-1", nil), monarch.ErrServerError)
		assert.Equal(t, 1, updateSplitsCalls, "UpdateSplits must never retry")
		_, err = adapter.GetTransaction(ctx, "txn-1")
		require.ErrorIs(t, err, monarch.ErrServerError)
		assert.Equal(t, 1, getTxCalls)
		_, err = adapter.GetSplits(ctx, "txn-1")
		require.ErrorIs(t, err, monarch.ErrServerError)
		assert.Equal(t, 1, getSplitsCalls)

		assert.Contains(t, logBuf.String(), "Transient transaction update failed; retrying")
	})

	t.Run("permanent errors are not retried", func(t *testing.T) {
		updateCalls := 0
		setTagCalls := 0
		listTagCalls := 0
		createTagCalls := 0
		hhCalls := 0

		adapter := NewMonarchAdapter(&monarch.Client{
			Transactions: &stubTxService{
				updateFn: func(context.Context, string, *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
					updateCalls++
					return nil, permanentErr
				},
			},
			Tags: &stubTagService{
				setFn: func(context.Context, string, ...string) error {
					setTagCalls++
					return permanentErr
				},
				listFn: func(context.Context) ([]*monarch.Tag, error) {
					listTagCalls++
					return nil, permanentErr
				},
				createFn: func(context.Context, string, string) (*monarch.Tag, error) {
					createTagCalls++
					return nil, permanentErr
				},
			},
			Household: &stubHouseholdService{
				getFn: func(context.Context) (*monarch.Household, error) {
					hhCalls++
					return nil, permanentErr
				},
			},
		}, MonarchAdapterOptions{
			RetryPolicy: MonarchRetryPolicy{
				UpdateTransaction:  3,
				SetTransactionTags: 3,
				ListTags:           3,
				CreateTag:          3,
				GetHousehold:       3,
			},
		})

		ctx := context.Background()
		require.ErrorIs(t, adapter.UpdateTransaction(ctx, "txn-1", &monarch.UpdateTransactionParams{}), permanentErr)
		require.ErrorIs(t, adapter.SetTransactionTags(ctx, "txn-1", "t1"), permanentErr)
		_, err := adapter.ListTags(ctx)
		require.ErrorIs(t, err, permanentErr)
		_, err = adapter.CreateTag(ctx, "itemized", "#112233")
		require.ErrorIs(t, err, permanentErr)
		_, err = adapter.GetHousehold(ctx)
		require.ErrorIs(t, err, permanentErr)

		assert.Equal(t, 1, updateCalls)
		assert.Equal(t, 1, setTagCalls)
		assert.Equal(t, 1, listTagCalls)
		assert.Equal(t, 1, createTagCalls)
		assert.Equal(t, 1, hhCalls)
	})
}

func TestMonarchAdapter_CancellationAndDeadlineStopRetries(t *testing.T) {
	retryableErr := monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 503 (Service Unavailable)")

	t.Run("canceled context stops retry after attempt 1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		adapter := NewMonarchAdapter(&monarch.Client{
			Transactions: &stubTxService{
				updateFn: func(context.Context, string, *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
					calls++
					cancel()
					return nil, retryableErr
				},
			},
		}, MonarchAdapterOptions{
			RetryPolicy: MonarchRetryPolicy{UpdateTransaction: 3},
		})

		err := adapter.UpdateTransaction(ctx, "txn-cancel", &monarch.UpdateTransactionParams{})
		require.ErrorIs(t, err, monarch.ErrServerError)
		assert.Equal(t, 1, calls)
	})

	t.Run("expired deadline stops retry after attempt 1", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		calls := 0
		adapter := NewMonarchAdapter(&monarch.Client{
			Tags: &stubTagService{
				setFn: func(context.Context, string, ...string) error {
					calls++
					return retryableErr
				},
			},
		}, MonarchAdapterOptions{
			RetryPolicy: MonarchRetryPolicy{SetTransactionTags: 3},
		})

		err := adapter.SetTransactionTags(ctx, "txn-deadline", "tag-1")
		require.ErrorIs(t, err, monarch.ErrServerError)
		assert.Equal(t, 1, calls)
	})

	t.Run("QueryTransactions stops pagination when context is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		pagesFetched := 0
		adapter := NewMonarchAdapter(&monarch.Client{
			Transactions: &stubTxService{
				queryFn: func(_ context.Context, _, _ time.Time, offset, _ int) (*monarch.TransactionList, error) {
					pagesFetched++
					cancel()
					return &monarch.TransactionList{
						Transactions: []*monarch.Transaction{{ID: "p1"}},
						HasMore:      true,
						NextOffset:   offset + 1,
					}, nil
				},
			},
		}, MonarchAdapterOptions{})

		_, err := adapter.QueryTransactions(ctx, time.Now().Add(-24*time.Hour), time.Now())
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, pagesFetched)

		// Already-canceled context fetches zero pages.
		pagesFetched = 0
		_, err = adapter.QueryTransactions(ctx, time.Now().Add(-24*time.Hour), time.Now())
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, pagesFetched)
	})
}

func TestMonarchAdapter_OnCallAuditEventsAcrossRetries(t *testing.T) {
	retryableErr := monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 502 (Bad Gateway)")
	var events []MonarchCallEvent

	updateAttempt := 0
	adapter := NewMonarchAdapter(&monarch.Client{
		Transactions: &stubTxService{
			updateFn: func(_ context.Context, id string, _ *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
				updateAttempt++
				// Intent must already be recorded before each write attempt dispatches.
				require.NotEmpty(t, events)
				last := events[len(events)-1]
				assert.Equal(t, MonarchCallPhaseIntent, last.Phase)
				assert.Equal(t, "Transactions.Update", last.Method)
				assert.Equal(t, id, last.TransactionID)
				if updateAttempt == 1 {
					return nil, retryableErr
				}
				return &monarch.Transaction{ID: id}, nil
			},
			getFn: func(_ context.Context, id string) (*monarch.TransactionDetails, error) {
				return &monarch.TransactionDetails{Transaction: &monarch.Transaction{ID: id}}, nil
			},
			getSplitsFn: func(context.Context, string) ([]*monarch.TransactionSplit, error) {
				return []*monarch.TransactionSplit{{ID: "s1"}}, nil
			},
			updateSplitsFn: func(_ context.Context, id string, _ []*monarch.TransactionSplit) error {
				// Split recovery relies on the intent record existing before Monarch receives the write.
				require.NotEmpty(t, events)
				last := events[len(events)-1]
				assert.Equal(t, MonarchCallPhaseIntent, last.Phase)
				assert.Equal(t, "Transactions.UpdateSplits", last.Method)
				assert.Equal(t, id, last.TransactionID)
				return nil
			},
		},
	}, MonarchAdapterOptions{
		RetryPolicy: MonarchRetryPolicy{UpdateTransaction: 2},
		OnCall: func(_ context.Context, event MonarchCallEvent) {
			events = append(events, event)
		},
	})

	ctx := context.Background()
	notes := "Groceries"
	require.NoError(t, adapter.UpdateTransaction(ctx, "txn-1", &monarch.UpdateTransactionParams{Notes: &notes}))
	_, err := adapter.GetTransaction(ctx, "txn-1")
	require.NoError(t, err)
	_, err = adapter.GetSplits(ctx, "txn-1")
	require.NoError(t, err)
	require.NoError(t, adapter.UpdateSplits(ctx, "txn-1", []*monarch.TransactionSplit{{CategoryID: "cat-1", Amount: -10}}))

	require.Len(t, events, 8)
	// UpdateTransaction attempt 1 (failed) + attempt 2 (succeeded)
	assert.Equal(t, MonarchCallPhaseIntent, events[0].Phase)
	assert.Equal(t, "Transactions.Update", events[0].Method)
	assert.Equal(t, "txn-1", events[0].TransactionID)
	assert.Equal(t, MonarchCallPhaseCompleted, events[1].Phase)
	assert.ErrorIs(t, events[1].Err, monarch.ErrServerError)
	assert.Equal(t, MonarchCallPhaseIntent, events[2].Phase)
	assert.Equal(t, MonarchCallPhaseCompleted, events[3].Phase)
	assert.NoError(t, events[3].Err)
	assert.NotNil(t, events[3].Response)
	// GetTransaction and GetSplits emit completed only
	assert.Equal(t, MonarchCallPhaseCompleted, events[4].Phase)
	assert.Equal(t, "Transactions.Get", events[4].Method)
	assert.Equal(t, MonarchCallPhaseCompleted, events[5].Phase)
	assert.Equal(t, "Transactions.GetSplits", events[5].Method)
	// UpdateSplits emits intent + completed
	assert.Equal(t, MonarchCallPhaseIntent, events[6].Phase)
	assert.Equal(t, "Transactions.UpdateSplits", events[6].Method)
	assert.Equal(t, MonarchCallPhaseCompleted, events[7].Phase)
	assert.Equal(t, "Transactions.UpdateSplits", events[7].Method)
	assert.Equal(t, map[string]any{"ok": true, "split_count": 1}, events[7].Response)
}

func TestMonarchAdapter_QueryTransactionsPaginationAndFiltering(t *testing.T) {
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 31, 0, 0, 0, 0, time.UTC)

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
	var limits []int
	adapter := NewMonarchAdapter(&monarch.Client{
		Transactions: &stubTxService{
			queryFn: func(_ context.Context, gotStart, gotEnd time.Time, offset, limit int) (*monarch.TransactionList, error) {
				assert.True(t, gotStart.Equal(start), "expected exact start date")
				assert.True(t, gotEnd.Equal(end), "expected exact end date")
				offsets = append(offsets, offset)
				limits = append(limits, limit)
				return pages[len(offsets)-1], nil
			},
		},
	}, MonarchAdapterOptions{})

	got, err := adapter.QueryTransactions(context.Background(), start, end)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, []string{"p1", "p2"}, []string{got[0].ID, got[1].ID})
	assert.Equal(t, []int{0, 500, 501}, offsets)
	assert.Equal(t, []int{monarchQueryPageLimit, monarchQueryPageLimit, monarchQueryPageLimit}, limits)

	t.Run("nil list terminates cleanly", func(t *testing.T) {
		nilAdapter := NewMonarchAdapter(&monarch.Client{
			Transactions: &stubTxService{
				queryFn: func(context.Context, time.Time, time.Time, int, int) (*monarch.TransactionList, error) {
					return nil, nil
				},
			},
		}, MonarchAdapterOptions{})
		res, err := nilAdapter.QueryTransactions(context.Background(), start, end)
		require.NoError(t, err)
		assert.Empty(t, res)
	})

	t.Run("page error stops pagination and returns error", func(t *testing.T) {
		errAdapter := NewMonarchAdapter(&monarch.Client{
			Transactions: &stubTxService{
				queryFn: func(context.Context, time.Time, time.Time, int, int) (*monarch.TransactionList, error) {
					return nil, errors.New("boom")
				},
			},
		}, MonarchAdapterOptions{})
		_, err := errAdapter.QueryTransactions(context.Background(), start, end)
		assert.ErrorContains(t, err, "boom")
	})
}

func TestMonarchAdapter_ListCategories(t *testing.T) {
	want := []*monarch.TransactionCategory{{ID: "groc", Name: "Groceries"}}
	adapter := NewMonarchAdapter(&monarch.Client{
		Transactions: &stubTxService{
			categories: &stubCatService{
				listFn: func(context.Context) ([]*monarch.TransactionCategory, error) {
					return want, nil
				},
			},
		},
	}, MonarchAdapterOptions{})

	got, err := adapter.ListCategories(context.Background())
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestMonarchAdapter_WriteAuthErrorsWrapErrMonarchAuth(t *testing.T) {
	ctx := context.Background()

	t.Run("stub auth errors wrap ErrMonarchAuth without retrying", func(t *testing.T) {
		tests := []struct {
			name    string
			rawErr  error
			wantRaw error
		}{
			{
				name:    "monarch sentinel ErrNotAuthenticated",
				rawErr:  monarch.ErrNotAuthenticated,
				wantRaw: monarch.ErrNotAuthenticated,
			},
			{
				name:    "monarch sentinel ErrSessionExpired",
				rawErr:  monarch.ErrSessionExpired,
				wantRaw: monarch.ErrSessionExpired,
			},
			{
				name:   "raw internal not authenticated error without monarch text",
				rawErr: errors.New("not authenticated"),
			},
			{
				name:   "structured 401 API error",
				rawErr: &monarch.Error{Code: "UNAUTHORIZED", StatusCode: http.StatusUnauthorized, Message: "token rejected"},
			},
			{
				name:   "structured 403 API error",
				rawErr: &monarch.Error{Code: "FORBIDDEN", StatusCode: http.StatusForbidden, Message: "access denied"},
			},
			{
				name:   "already wrapped ErrMonarchAuth is not double-wrapped",
				rawErr: ErrMonarchAuth,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				updateCalls := 0
				splitCalls := 0
				tagCalls := 0
				adapter := NewMonarchAdapter(&monarch.Client{
					Transactions: &stubTxService{
						updateFn: func(context.Context, string, *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
							updateCalls++
							return nil, tt.rawErr
						},
						updateSplitsFn: func(context.Context, string, []*monarch.TransactionSplit) error {
							splitCalls++
							return tt.rawErr
						},
					},
					Tags: &stubTagService{
						setFn: func(context.Context, string, ...string) error {
							tagCalls++
							return tt.rawErr
						},
					},
				}, MonarchAdapterOptions{
					RetryPolicy: MonarchRetryPolicy{UpdateTransaction: 3, SetTransactionTags: 3},
				})

				updateErr := adapter.UpdateTransaction(ctx, "txn-1", &monarch.UpdateTransactionParams{})
				require.Error(t, updateErr)
				assert.ErrorIs(t, updateErr, ErrMonarchAuth)
				assert.True(t, IsMonarchAuthError(updateErr))
				assert.Equal(t, 1, updateCalls, "auth failures must not be retried")
				if tt.wantRaw != nil {
					assert.ErrorIs(t, updateErr, tt.wantRaw)
				}
				if errors.Is(tt.rawErr, ErrMonarchAuth) {
					assert.Equal(t, ErrMonarchAuth, updateErr)
				}

				splitErr := adapter.UpdateSplits(ctx, "txn-1", []*monarch.TransactionSplit{{CategoryID: "cat-1", Amount: 15}})
				require.Error(t, splitErr)
				assert.ErrorIs(t, splitErr, ErrMonarchAuth)
				assert.True(t, IsMonarchAuthError(splitErr))
				assert.Equal(t, 1, splitCalls)
				if tt.wantRaw != nil {
					assert.ErrorIs(t, splitErr, tt.wantRaw)
				}
				if errors.Is(tt.rawErr, ErrMonarchAuth) {
					assert.Equal(t, ErrMonarchAuth, splitErr)
				}

				tagErr := adapter.SetTransactionTags(ctx, "txn-1", "tag-1")
				require.Error(t, tagErr)
				assert.ErrorIs(t, tagErr, ErrMonarchAuth)
				assert.True(t, IsMonarchAuthError(tagErr))
				assert.Equal(t, 1, tagCalls, "auth failures must not be retried")
				if tt.wantRaw != nil {
					assert.ErrorIs(t, tagErr, tt.wantRaw)
				}
				if errors.Is(tt.rawErr, ErrMonarchAuth) {
					assert.Equal(t, ErrMonarchAuth, tagErr)
				}
			})
		}
	})

	t.Run("real monarch-go HTTP 401 and 403 write responses wrap ErrMonarchAuth", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"error":"expired"}`, status)
				}))
				defer srv.Close()

				mClient, err := monarch.NewClient(&monarch.ClientOptions{
					BaseURL:    srv.URL,
					HTTPClient: srv.Client(),
					Cookie:     "sessionid=expired; csrftoken=csrf",
				})
				require.NoError(t, err)

				adapter := NewMonarchAdapter(mClient, MonarchAdapterOptions{
					RetryPolicy: MonarchRetryPolicy{UpdateTransaction: 2, SetTransactionTags: 2},
				})

				notes := "Refund"
				updateErr := adapter.UpdateTransaction(ctx, "txn-ref", &monarch.UpdateTransactionParams{Notes: &notes})
				require.Error(t, updateErr)
				assert.ErrorIs(t, updateErr, ErrMonarchAuth)
				assert.True(t, IsMonarchAuthError(updateErr))

				splitErr := adapter.UpdateSplits(ctx, "txn-ref", []*monarch.TransactionSplit{{CategoryID: "cat-1", Amount: 15}})
				require.Error(t, splitErr)
				assert.ErrorIs(t, splitErr, ErrMonarchAuth)
				assert.True(t, IsMonarchAuthError(splitErr))

				tagErr := adapter.SetTransactionTags(ctx, "txn-ref", "tag-1")
				require.Error(t, tagErr)
				assert.ErrorIs(t, tagErr, ErrMonarchAuth)
				assert.True(t, IsMonarchAuthError(tagErr))
			})
		}
	})
}
