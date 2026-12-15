package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

func TestCategoriesHandler_List(t *testing.T) {
	t.Run("rejects invalid boolean query params with 400", func(t *testing.T) {
		h := NewCategoriesHandler(nil, nil)
		for _, q := range []string{"?eligible=nope", "?include_disabled=maybe"} {
			rec := httptest.NewRecorder()
			h.List(rec, httptest.NewRequest(http.MethodGet, "/api/categories"+q, nil))
			assert.Equal(t, http.StatusBadRequest, rec.Code, q)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
		}
	})

	t.Run("returns 503 service_unavailable when Monarch is unconfigured", func(t *testing.T) {
		cases := []struct {
			name        string
			provider    MonarchProvider
			wantMessage string
		}{
			{"nil provider", nil, "Monarch is not configured"},
			{"missing cookie sentinel", func() (*monarch.Client, error) { return nil, clients.ErrMissingMonarchCookie() }, "Monarch is not configured"},
			{"nil client without error", func() (*monarch.Client, error) { return nil, nil }, "Monarch is not configured"},
			{"generic init error", func() (*monarch.Client, error) { return nil, errors.New("keyring locked") }, "Monarch client is unavailable"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := NewCategoriesHandler(&config.Config{}, tc.provider)
				rec := httptest.NewRecorder()
				h.List(rec, httptest.NewRequest(http.MethodGet, "/api/categories", nil))

				assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
				var apiErr dto.APIError
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
				assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
				assert.Equal(t, tc.wantMessage, apiErr.Message)
			})
		}
	})

	t.Run("returns 502 monarch_auth_failed (not 401) when Monarch rejects expired cookie", func(t *testing.T) {
		// Upstream HTTP 401 from Monarch GraphQL API.
		mClient := newTestMonarchClient(t, func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnauthorized, map[string]any{
				"detail": "Authentication credentials were not provided.",
			}), nil
		})
		h := NewCategoriesHandler(&config.Config{}, func() (*monarch.Client, error) { return mClient, nil })
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/categories", nil))

		assert.Equal(t, http.StatusBadGateway, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, apiErr.Code)

		// Also when provider itself returns ErrMonarchAuth.
		hProvAuth := NewCategoriesHandler(&config.Config{}, func() (*monarch.Client, error) {
			return nil, clients.ErrMonarchAuth
		})
		recProv := httptest.NewRecorder()
		hProvAuth.List(recProv, httptest.NewRequest(http.MethodGet, "/api/categories", nil))
		assert.Equal(t, http.StatusBadGateway, recProv.Code)
		var provErr dto.APIError
		require.NoError(t, json.NewDecoder(recProv.Body).Decode(&provErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, provErr.Code)
	})

	t.Run("returns 502 bad_gateway with sanitized message on non-auth upstream error", func(t *testing.T) {
		mClient := newTestMonarchClient(t, func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp timeout with session_id=secret123")
		})
		h := NewCategoriesHandler(&config.Config{}, func() (*monarch.Client, error) { return mClient, nil })
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/categories", nil))

		assert.Equal(t, http.StatusBadGateway, rec.Code)
		assert.NotContains(t, rec.Body.String(), "secret123")
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeBadGateway, apiErr.Code)
	})

	t.Run("filters eligible and disabled categories while computing counts and exclusions", func(t *testing.T) {
		mClient := newTestMonarchClient(t, func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, map[string]any{
				"data": map[string]any{
					"categories": []map[string]any{
						{
							"id":               "cat-groc",
							"name":             "Groceries",
							"icon":             "cart",
							"isSystemCategory": false,
							"isDisabled":       false,
							"group":            map[string]any{"id": "grp-food", "name": "Food", "type": "expense"},
						},
						{
							"id":               "cat-excl",
							"name":             "Uncategorized",
							"isSystemCategory": true,
							"isDisabled":       false,
							"group":            map[string]any{"id": "grp-other", "name": "Other", "type": "expense"},
						},
						{
							"id":               "cat-inc",
							"name":             "Paychecks",
							"isSystemCategory": true,
							"isDisabled":       false,
							"group":            map[string]any{"id": "grp-inc", "name": "Income", "type": "income"},
						},
						{
							"id":               "cat-dis",
							"name":             "Old Category",
							"isSystemCategory": false,
							"isDisabled":       true,
							"group":            map[string]any{"id": "grp-food", "name": "Food", "type": "expense"},
						},
					},
				},
			}), nil
		})

		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				ExcludeCategories: []string{"Uncategorized"},
			},
		}
		h := NewCategoriesHandler(cfg, func() (*monarch.Client, error) { return mClient, nil })

		// Default: active categories only (excludes disabled), marks eligibility.
		recDefault := httptest.NewRecorder()
		h.List(recDefault, httptest.NewRequest(http.MethodGet, "/api/categories", nil))
		require.Equal(t, http.StatusOK, recDefault.Code)
		var respDefault dto.CategoryListResponse
		require.NoError(t, json.NewDecoder(recDefault.Body).Decode(&respDefault))
		assert.Equal(t, 4, respDefault.TotalCount)
		assert.Equal(t, 1, respDefault.EligibleCount)
		assert.Equal(t, []string{"Uncategorized"}, respDefault.ExcludedCategories)
		require.Len(t, respDefault.Categories, 3)
		assert.Equal(t, "cat-groc", respDefault.Categories[0].ID)
		assert.Equal(t, "cart", respDefault.Categories[0].Icon)
		assert.True(t, respDefault.Categories[0].Eligible)
		assert.False(t, respDefault.Categories[0].IsDisabled)
		require.NotNil(t, respDefault.Categories[0].Group)
		assert.Equal(t, "Food", respDefault.Categories[0].Group.Name)
		assert.False(t, respDefault.Categories[1].Eligible)
		assert.False(t, respDefault.Categories[2].Eligible)

		// eligible=true: only eligible expense categories.
		recEligible := httptest.NewRecorder()
		h.List(recEligible, httptest.NewRequest(http.MethodGet, "/api/categories?eligible=true", nil))
		require.Equal(t, http.StatusOK, recEligible.Code)
		var respEligible dto.CategoryListResponse
		require.NoError(t, json.NewDecoder(recEligible.Body).Decode(&respEligible))
		assert.Equal(t, 4, respEligible.TotalCount)
		assert.Equal(t, 1, respEligible.EligibleCount)
		require.Len(t, respEligible.Categories, 1)
		assert.Equal(t, "cat-groc", respEligible.Categories[0].ID)

		// include_disabled=true: includes disabled categories with eligible=false.
		recAll := httptest.NewRecorder()
		h.List(recAll, httptest.NewRequest(http.MethodGet, "/api/categories?include_disabled=true", nil))
		require.Equal(t, http.StatusOK, recAll.Code)
		var respAll dto.CategoryListResponse
		require.NoError(t, json.NewDecoder(recAll.Body).Decode(&respAll))
		require.Len(t, respAll.Categories, 4)
		assert.Equal(t, "cat-dis", respAll.Categories[3].ID)
		assert.True(t, respAll.Categories[3].IsDisabled)
		assert.False(t, respAll.Categories[3].Eligible)
	})
}
