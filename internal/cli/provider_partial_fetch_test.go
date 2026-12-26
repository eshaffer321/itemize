package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubPartialFetchProvider struct {
	name    string
	display string
	result  providers.FetchResult
	err     error
}

func (p *stubPartialFetchProvider) Name() string        { return p.name }
func (p *stubPartialFetchProvider) DisplayName() string { return p.display }
func (p *stubPartialFetchProvider) FetchOrders(_ context.Context, _ providers.FetchOptions) (providers.FetchResult, error) {
	return p.result, p.err
}
func (p *stubPartialFetchProvider) GetOrderDetails(_ context.Context, _ string) (providers.Order, error) {
	return nil, errors.New("not implemented")
}
func (p *stubPartialFetchProvider) HealthCheck(_ context.Context) error { return nil }

type stubPartialTxService struct{ monarch.TransactionService }

func (stubPartialTxService) Categories() monarch.TransactionCategoryService {
	return stubPartialCategoryService{}
}
func (stubPartialTxService) Query() monarch.TransactionQueryBuilder {
	return &stubPartialQueryBuilder{}
}

type stubPartialCategoryService struct {
	monarch.TransactionCategoryService
}

func (stubPartialCategoryService) List(_ context.Context) ([]*monarch.TransactionCategory, error) {
	return []*monarch.TransactionCategory{
		{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
	}, nil
}

type stubPartialQueryBuilder struct {
	monarch.TransactionQueryBuilder
}

func (q *stubPartialQueryBuilder) Between(_, _ time.Time) monarch.TransactionQueryBuilder { return q }
func (q *stubPartialQueryBuilder) Limit(_ int) monarch.TransactionQueryBuilder            { return q }
func (q *stubPartialQueryBuilder) Offset(_ int) monarch.TransactionQueryBuilder           { return q }
func (q *stubPartialQueryBuilder) Execute(_ context.Context) (*monarch.TransactionList, error) {
	return &monarch.TransactionList{}, nil
}

type stubOrder struct {
	id       string
	date     time.Time
	total    float64
	provider string
}

func (o *stubOrder) GetID() string                   { return o.id }
func (o *stubOrder) GetDate() time.Time              { return o.date }
func (o *stubOrder) GetTotal() float64               { return o.total }
func (o *stubOrder) GetSubtotal() float64            { return o.total }
func (o *stubOrder) GetTax() float64                 { return 0 }
func (o *stubOrder) GetTip() float64                 { return 0 }
func (o *stubOrder) GetFees() float64                { return 0 }
func (o *stubOrder) GetItems() []providers.OrderItem { return nil }
func (o *stubOrder) GetProviderName() string         { return o.provider }
func (o *stubOrder) GetRawData() interface{}         { return nil }

func TestProviderPartialFetch_SummaryJSONAndExitCode(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mClient := &monarch.Client{Transactions: stubPartialTxService{}}

	t.Run("mixed partial error exits 1 and marks JSON not OK", func(t *testing.T) {
		partial := errors.New("target order ORD-2: HTTP 500")
		usable := &stubOrder{id: "ORD-OK", date: now.AddDate(0, 0, -1), total: 25.00, provider: "Target"}
		prov := &stubPartialFetchProvider{
			name:    "target",
			display: "Target",
			result: providers.FetchResult{
				Orders:        []providers.Order{usable},
				PartialErrors: []error{partial},
			},
		}
		orch := sync.NewOrchestrator(prov, &clients.Clients{Monarch: mClient}, nil, logger)
		res, err := orch.Run(context.Background(), sync.Options{LookbackDays: 7, DryRun: true})
		require.NoError(t, err)
		assert.Equal(t, 1, res.FetchSummary.OrdersFetched)
		require.Len(t, res.OrderReports, 1)
		assert.Equal(t, "ORD-OK", res.OrderReports[0].OrderID)
		assert.Equal(t, 1, res.ErrorCount)
		assert.Equal(t, ExitCodeError, exitCodeForProviderSync(res, "target"))

		out, jsonErr := buildProviderSyncJSONOutput(targets.Target{Provider: "target"}, "", SyncFlags{JSON: true}, res, nil, now, 0)
		require.NoError(t, jsonErr)
		assert.False(t, out.OK)
		require.Len(t, out.Errors, 1)
		assert.Contains(t, out.Errors[0], "ORD-2")
		require.Len(t, out.Orders, 1)
		assert.Equal(t, "ORD-OK", out.Orders[0].OrderID)

		var buf bytes.Buffer
		FprintSyncSummary(&buf, res, nil, true, false)
		assert.Contains(t, buf.String(), "Errors=1")
	})

	t.Run("fatal all-failed fetch returns error from orchestrator", func(t *testing.T) {
		fatalErr := errors.New("failed to fetch any Target order details (2 failed)")
		prov := &stubPartialFetchProvider{name: "target", display: "Target", err: fatalErr}
		orch := sync.NewOrchestrator(prov, &clients.Clients{Monarch: mClient}, nil, logger)
		_, err := orch.Run(context.Background(), sync.Options{LookbackDays: 7, DryRun: true})
		require.ErrorIs(t, err, fatalErr)
	})

	t.Run("clean fetch exits 0 and marks JSON OK", func(t *testing.T) {
		prov := &stubPartialFetchProvider{name: "target", display: "Target"}
		orch := sync.NewOrchestrator(prov, &clients.Clients{Monarch: mClient}, nil, logger)
		res, err := orch.Run(context.Background(), sync.Options{LookbackDays: 7, DryRun: true})
		require.NoError(t, err)
		assert.Equal(t, 0, res.ErrorCount)
		assert.Equal(t, ExitCodeOK, exitCodeForProviderSync(res, "target"))

		out, jsonErr := buildProviderSyncJSONOutput(targets.Target{Provider: "target"}, "", SyncFlags{JSON: true}, res, nil, now, 0)
		require.NoError(t, jsonErr)
		assert.True(t, out.OK)
	})
}
