package handlers_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

func TestItemsHandler_Search(t *testing.T) {
	t.Run("returns empty results when no matches", func(t *testing.T) {
		repo := storage.NewMockRepository()
		handler := handlers.NewItemsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/items/search?q=nonexistent", nil)
		rec := httptest.NewRecorder()

		handler.Search(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.ItemSearchResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Empty(t, response.Items)
		assert.Equal(t, "nonexistent", response.Query)
		assert.Equal(t, 0, response.Count)
	})

	t.Run("returns matching items", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-1",
			Provider:  "walmart",
			OrderDate: time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC),
			Items: []storage.OrderItem{
				{Name: "Organic Milk", TotalPrice: 5.99, Category: "Groceries"},
				{Name: "Bread", TotalPrice: 2.50, Category: "Groceries"},
			},
		})
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-2",
			Provider:  "costco",
			OrderDate: time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC),
			Items: []storage.OrderItem{
				{Name: "Almond Milk", TotalPrice: 4.99, Category: "Groceries"},
			},
		})

		handler := handlers.NewItemsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/items/search?q=milk", nil)
		rec := httptest.NewRecorder()

		handler.Search(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.ItemSearchResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, "milk", response.Query)
		assert.Equal(t, 2, response.Count)
		assert.Len(t, response.Items, 2)
	})

	t.Run("respects limit parameter", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-1",
			Provider:  "walmart",
			OrderDate: time.Now(),
			Items: []storage.OrderItem{
				{Name: "Item A", TotalPrice: 1.00},
				{Name: "Item B", TotalPrice: 2.00},
				{Name: "Item C", TotalPrice: 3.00},
			},
		})

		handler := handlers.NewItemsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/items/search?q=item&limit=2", nil)
		rec := httptest.NewRecorder()

		handler.Search(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.ItemSearchResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Len(t, response.Items, 2)
	})

	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		handler := handlers.NewItemsHandler(nil)
		req := httptest.NewRequest(http.MethodGet, "/api/items/search?q=milk", nil)
		rec := httptest.NewRecorder()

		handler.Search(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var response dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, response.Code)
		assert.Equal(t, "storage is not configured", response.Message)
	})

	t.Run("returns 400 when query is missing", func(t *testing.T) {
		repo := storage.NewMockRepository()
		handler := handlers.NewItemsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/items/search", nil)
		rec := httptest.NewRecorder()

		handler.Search(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var response dto.APIError
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, dto.ErrCodeBadRequest, response.Code)
	})

	t.Run("result contains order context", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-123",
			Provider:  "costco",
			OrderDate: time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
			Items: []storage.OrderItem{
				{Name: "Shampoo", TotalPrice: 8.99, Category: "Personal Care"},
			},
		})

		handler := handlers.NewItemsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/items/search?q=shampoo", nil)
		rec := httptest.NewRecorder()

		handler.Search(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.ItemSearchResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		require.Len(t, response.Items, 1)
		item := response.Items[0]
		assert.Equal(t, "ORDER-123", item.OrderID)
		assert.Equal(t, "costco", item.Provider)
		assert.Equal(t, "Shampoo", item.ItemName)
		assert.Equal(t, 8.99, item.ItemPrice)
		assert.Equal(t, "Personal Care", item.Category)
	})

	t.Run("returns 400 when query is whitespace only", func(t *testing.T) {
		repo := storage.NewMockRepository()
		handler := handlers.NewItemsHandler(repo)

		for _, rawQ := range []string{"%20%20%20", "%09%0A"} {
			req := httptest.NewRequest(http.MethodGet, "/api/items/search?q="+rawQ, nil)
			rec := httptest.NewRecorder()
			handler.Search(rec, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			var response dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
			assert.Equal(t, dto.ErrCodeBadRequest, response.Code)
		}
	})

	t.Run("trims surrounding whitespace and echoes trimmed query", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-1",
			Provider:  "walmart",
			OrderDate: time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC),
			Items: []storage.OrderItem{
				{Name: "Organic Milk", TotalPrice: 5.99, Category: "Groceries"},
			},
		})
		handler := handlers.NewItemsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/items/search?q=%20milk%20", nil)
		rec := httptest.NewRecorder()
		handler.Search(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var response dto.ItemSearchResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
		assert.Equal(t, "milk", response.Query)
		assert.Equal(t, 1, response.Count)
	})

	t.Run("matches and returns item SKU", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-SKU",
			Provider:  "amazon",
			OrderDate: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
			Items: []storage.OrderItem{
				{Name: "USB-C Cable", TotalPrice: 19.99, SKU: "B0EXAMPLE1", Category: "Electronics"},
			},
		})
		handler := handlers.NewItemsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/items/search?q=b0example1", nil)
		rec := httptest.NewRecorder()
		handler.Search(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var response dto.ItemSearchResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
		require.Len(t, response.Items, 1)
		assert.Equal(t, "ORDER-SKU", response.Items[0].OrderID)
		assert.Equal(t, "USB-C Cable", response.Items[0].ItemName)
		assert.Equal(t, "B0EXAMPLE1", response.Items[0].SKU)
	})
}
