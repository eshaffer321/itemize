package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
)

// newPagedMonarchClient serves total transactions across offset/limit pages.
// Every transaction is a "Walmart" charge; the oldest one (last index) is the
// one a capped fetch would drop.
func newPagedMonarchClient(t *testing.T, total int, calls *int) *monarch.Client {
	return newPagedMonarchClientWithShift(t, total, calls, false)
}

// newPagedMonarchClientWithShift, when shift is true, simulates a row
// inserted between page requests: every page after the first starts one row
// early, repeating the previous page's last transaction.
func newPagedMonarchClientWithShift(t *testing.T, total int, calls *int, shift bool) *monarch.Client {
	t.Helper()
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			*calls++
			var req struct {
				Variables struct {
					Offset int `json:"offset"`
					Limit  int `json:"limit"`
				} `json:"variables"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			results := []map[string]any{}
			startAt := req.Variables.Offset
			reportedTotal := total
			if shift && startAt > 0 {
				startAt--
				reportedTotal = total + 1
			}
			for i := startAt; i < total && i < startAt+req.Variables.Limit; i++ {
				results = append(results, map[string]any{
					"id":       fmt.Sprintf("tx-%d", i),
					"amount":   -10.0,
					"date":     "2026-11-01",
					"merchant": map[string]any{"id": "m1", "name": "Walmart"},
				})
			}
			out, _ := json.Marshal(map[string]any{"data": map[string]any{"allTransactions": map[string]any{
				"totalCount": reportedTotal,
				"results":    results,
			}}})
			hdr := make(http.Header)
			hdr.Set("Content-Type", "application/json")
			return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(bytes.NewReader(out))}, nil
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

// A busy account can hold more than one page of transactions in the
// lookback window. Stopping at the first page silently drops the oldest
// charges, so their orders never match.
func TestOrchestrator_FetchMonarchTransactions_FetchesAllPages(t *testing.T) {
	calls := 0
	mClient := newPagedMonarchClient(t, 1201, &calls)

	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("Walmart").Maybe()
	orch := NewOrchestrator(mockProvider, &clients.Clients{Monarch: mClient}, nil, reconciliationTestLogger())

	txs, err := orch.fetchMonarchTransactions(context.Background(), Options{LookbackDays: 60})
	require.NoError(t, err)
	assert.Equal(t, 1201, len(txs), "every page must be fetched")
	assert.Equal(t, "tx-1200", txs[len(txs)-1].ID, "oldest transaction must be included")
	assert.Equal(t, 3, calls)
}

func TestOrchestrator_FetchMonarchTransactions_SinglePageMakesOneCall(t *testing.T) {
	calls := 0
	mClient := newPagedMonarchClient(t, 42, &calls)

	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("Walmart").Maybe()
	orch := NewOrchestrator(mockProvider, &clients.Clients{Monarch: mClient}, nil, reconciliationTestLogger())

	txs, err := orch.fetchMonarchTransactions(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 42, len(txs))
	assert.Equal(t, 1, calls)
}

// Offsets can shift between page requests (a transaction posts mid-fetch),
// repeating a row at the page boundary. A duplicated charge would let the
// subset matcher count one charge twice.
func TestOrchestrator_FetchMonarchTransactions_DeduplicatesAcrossPages(t *testing.T) {
	calls := 0
	mClient := newPagedMonarchClientWithShift(t, 1000, &calls, true)

	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("Walmart").Maybe()
	orch := NewOrchestrator(mockProvider, &clients.Clients{Monarch: mClient}, nil, reconciliationTestLogger())

	txs, err := orch.fetchMonarchTransactions(context.Background(), Options{LookbackDays: 60})
	require.NoError(t, err)
	assert.Equal(t, 3, calls)
	assert.Len(t, txs, 1000)
	seen := map[string]bool{}
	for _, tx := range txs {
		assert.False(t, seen[tx.ID], "duplicate transaction %s", tx.ID)
		seen[tx.ID] = true
	}
	for i := 0; i < 1000; i++ {
		assert.True(t, seen[fmt.Sprintf("tx-%d", i)], "missing transaction tx-%d", i)
	}
}

func TestOrchestrator_FetchMonarchTransactions_StopsAtMaxPages(t *testing.T) {
	calls := 0
	mClient := newPagedMonarchClient(t, (maxMonarchPages+2)*monarchPageSize, &calls)

	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("Walmart").Maybe()
	orch := NewOrchestrator(mockProvider, &clients.Clients{Monarch: mClient}, nil, reconciliationTestLogger())

	txs, err := orch.fetchMonarchTransactions(context.Background(), Options{LookbackDays: 60})
	require.NoError(t, err)
	assert.Equal(t, maxMonarchPages, calls)
	assert.Len(t, txs, maxMonarchPages*monarchPageSize)
}
