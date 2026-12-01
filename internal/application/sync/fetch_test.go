package sync

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestFilterMonarchCategories(t *testing.T) {
	categories := []*monarch.TransactionCategory{
		nil,
		{
			ID:    "cat_groc",
			Name:  "Groceries",
			Group: &monarch.CategoryGroup{Name: "Food & Dining", Type: "expense"},
		},
		{
			ID:         "cat_disabled",
			Name:       "Old Budget",
			IsDisabled: true,
			Group:      &monarch.CategoryGroup{Name: "Other", Type: "expense"},
		},
		{
			ID:    "cat_income",
			Name:  "Paychecks",
			Group: &monarch.CategoryGroup{Name: "Income", Type: "income"},
		},
		{
			ID:    "cat_transfer",
			Name:  "Credit Card Payment",
			Group: &monarch.CategoryGroup{Name: "Transfers", Type: "transfer"},
		},
		{
			ID:    "cat_temp",
			Name:  "[TEMP] Amazon",
			Group: &monarch.CategoryGroup{Name: "Shopping", Type: "expense"},
		},
		{
			ID:   "cat_no_group",
			Name: "Pets",
		},
	}

	got := FilterMonarchCategories(categories, []string{"  [temp] amazon  "})

	require.Len(t, got, 2)
	assert.Equal(t, "cat_groc", got[0].ID)
	assert.Equal(t, "Groceries", got[0].Name)
	assert.Equal(t, "Food & Dining", got[0].GroupName)

	assert.Equal(t, "cat_no_group", got[1].ID)
	assert.Equal(t, "Pets", got[1].Name)
	assert.Equal(t, "", got[1].GroupName)
}

type stubTagClient struct {
	tags         []*monarch.Tag
	listErr      error
	createErr    error
	listCalls    int
	createCalls  int
	createdName  string
	createdColor string
	createdTag   *monarch.Tag
}

func (s *stubTagClient) ListTags(context.Context) ([]*monarch.Tag, error) {
	s.listCalls++
	return s.tags, s.listErr
}

func (s *stubTagClient) CreateTag(_ context.Context, name, color string) (*monarch.Tag, error) {
	s.createCalls++
	s.createdName = name
	s.createdColor = color
	if s.createErr != nil {
		return nil, s.createErr
	}
	if s.createdTag != nil {
		return s.createdTag, nil
	}
	return &monarch.Tag{ID: "created-tag-id", Name: name, Color: color}, nil
}

func TestOrchestrator_ResolveSyncTag(t *testing.T) {
	ctx := context.Background()

	t.Run("disabled when SyncTag is empty", func(t *testing.T) {
		tc := &stubTagClient{}
		orch := &Orchestrator{
			clients:   &clients.Clients{SyncTag: "   "},
			tagClient: tc,
			logger:    reconciliationTestLogger(),
		}
		require.NoError(t, orch.resolveSyncTag(ctx, Options{}))
		assert.Empty(t, orch.syncMeta.SyncTagID)
		assert.Equal(t, 0, tc.listCalls)
		assert.Equal(t, 0, tc.createCalls)
	})

	t.Run("dry-run never lists or creates tags", func(t *testing.T) {
		tc := &stubTagClient{}
		orch := &Orchestrator{
			clients:   &clients.Clients{SyncTag: "itemized"},
			tagClient: tc,
			logger:    reconciliationTestLogger(),
		}
		require.NoError(t, orch.resolveSyncTag(ctx, Options{DryRun: true}))
		assert.Empty(t, orch.syncMeta.SyncTagID)
		assert.Equal(t, 0, tc.listCalls)
		assert.Equal(t, 0, tc.createCalls)
	})

	t.Run("reuses existing tag case-insensitively and propagates to handlers", func(t *testing.T) {
		tc := &stubTagClient{
			tags: []*monarch.Tag{
				{ID: "tag-other", Name: "Vacation"},
				{ID: "tag-existing", Name: "Itemized"},
			},
		}
		sh := handlers.NewSimpleHandler(nil, nil, nil, nil)
		orch := &Orchestrator{
			provider:      &MockProvider{},
			clients:       &clients.Clients{SyncTag: "itemized"},
			tagClient:     tc,
			simpleHandler: sh,
			logger:        reconciliationTestLogger(),
		}
		orch.provider.(*MockProvider).On("DisplayName").Return("Costco").Maybe()

		require.NoError(t, orch.resolveSyncTag(ctx, Options{}))
		assert.Equal(t, "tag-existing", orch.syncMeta.SyncTagID)
		assert.Equal(t, 1, tc.listCalls)
		assert.Equal(t, 0, tc.createCalls)
	})

	t.Run("creates tag once when missing using configured color", func(t *testing.T) {
		tc := &stubTagClient{
			tags: []*monarch.Tag{{ID: "tag-1", Name: "Other"}},
		}
		orch := &Orchestrator{
			clients: &clients.Clients{
				SyncTag:      "itemized",
				SyncTagColor: "#22AA88",
			},
			tagClient: tc,
			logger:    reconciliationTestLogger(),
		}
		require.NoError(t, orch.resolveSyncTag(ctx, Options{}))
		assert.Equal(t, "created-tag-id", orch.syncMeta.SyncTagID)
		assert.Equal(t, 1, tc.listCalls)
		assert.Equal(t, 1, tc.createCalls)
		assert.Equal(t, "itemized", tc.createdName)
		assert.Equal(t, "#22AA88", tc.createdColor)
	})

	t.Run("returns error when ListTags or CreateTag fails", func(t *testing.T) {
		tcListErr := &stubTagClient{listErr: assert.AnError}
		orch1 := &Orchestrator{
			clients:   &clients.Clients{SyncTag: "itemized"},
			tagClient: tcListErr,
			logger:    reconciliationTestLogger(),
		}
		require.Error(t, orch1.resolveSyncTag(ctx, Options{}))

		tcCreateErr := &stubTagClient{createErr: assert.AnError}
		orch2 := &Orchestrator{
			clients:   &clients.Clients{SyncTag: "itemized"},
			tagClient: tcCreateErr,
			logger:    reconciliationTestLogger(),
		}
		require.Error(t, orch2.resolveSyncTag(ctx, Options{}))
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestMonarchClientWithStatus(t *testing.T, statusCode int, body string) *monarch.Client {
	t.Helper()
	httpClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: statusCode,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewBufferString(body)),
			}, nil
		}),
	}
	mClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL:    "https://monarch.test",
		HTTPClient: httpClient,
		Cookie:     "session_id=test",
	})
	require.NoError(t, err)
	return mClient
}

func TestOrchestrator_Run_FailsFastOnMonarchAuthBeforeFetchingOrders(t *testing.T) {
	mClient := newTestMonarchClientWithStatus(t, http.StatusUnauthorized, `{"error":"not authenticated"}`)

	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("Walmart")

	store := storage.NewMockRepository()
	orch := NewOrchestrator(mockProvider, &clients.Clients{Monarch: mClient}, store, reconciliationTestLogger())

	res, runErr := orch.Run(context.Background(), Options{
		DryRun:       true,
		LookbackDays: 14,
	})

	require.Error(t, runErr)
	assert.Nil(t, res)
	assert.ErrorIs(t, runErr, ErrMonarchAuth)
	assert.True(t, IsMonarchAuthError(runErr))
	assert.Contains(t, runErr.Error(), "monarch session expired or rejected (MONARCH_COOKIE)")
	assert.False(t, isProviderAuthFailure(runErr), "Monarch 401 must never be misclassified as a retail provider auth failure")
	mockProvider.AssertNotCalled(t, "FetchOrders", mock.Anything, mock.Anything)
}

func TestOrchestrator_FetchMonarchTransactions_AttributesMonarchAuthAndNetworkErrors(t *testing.T) {
	t.Run("401 wraps ErrMonarchAuth and names MONARCH_COOKIE", func(t *testing.T) {
		mClient := newTestMonarchClientWithStatus(t, http.StatusUnauthorized, `{"error":"not authenticated"}`)

		mockProvider := new(MockProvider)
		mockProvider.On("DisplayName").Return("Walmart").Maybe()
		orch := NewOrchestrator(mockProvider, &clients.Clients{Monarch: mClient}, nil, reconciliationTestLogger())

		_, fetchErr := orch.fetchMonarchTransactions(context.Background(), Options{LookbackDays: 14})
		require.Error(t, fetchErr)
		assert.ErrorIs(t, fetchErr, ErrMonarchAuth)
		assert.True(t, IsMonarchAuthError(fetchErr))
		assert.Contains(t, fetchErr.Error(), "MONARCH_COOKIE")
		assert.False(t, isProviderAuthFailure(fetchErr))
	})

	t.Run("502 names Monarch without ErrMonarchAuth", func(t *testing.T) {
		mClient := newTestMonarchClientWithStatus(t, http.StatusBadGateway, `bad gateway`)

		mockProvider := new(MockProvider)
		mockProvider.On("DisplayName").Return("Walmart").Maybe()
		orch := NewOrchestrator(mockProvider, &clients.Clients{Monarch: mClient}, nil, reconciliationTestLogger())

		_, fetchErr := orch.fetchMonarchTransactions(context.Background(), Options{LookbackDays: 14})
		require.Error(t, fetchErr)
		assert.NotErrorIs(t, fetchErr, ErrMonarchAuth)
		assert.False(t, IsMonarchAuthError(fetchErr))
		assert.Contains(t, fetchErr.Error(), "failed to fetch Monarch transactions")
		assert.False(t, isProviderAuthFailure(fetchErr))
	})
}
