package sync

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingRefundSplitter struct{}

func (failingRefundSplitter) SplitOrder(context.Context, providers.Order, *monarch.Transaction, []categorizer.Category, []*monarch.TransactionCategory) (*splitter.SplitResult, error) {
	return nil, errors.New("categorizer unavailable")
}

func (failingRefundSplitter) BuildSplitResult(order providers.Order, transaction *monarch.Transaction, items []categorizer.Item, categorizations []categorizer.ItemCategorization) (*splitter.SplitResult, error) {
	return splitter.BuildSplitResult(order, transaction, items, categorizations)
}

func (failingRefundSplitter) IncludeOrderLinks() bool { return true }

func TestFetchAmazonReturnsUsesProviderCapability(t *testing.T) {
	records := []amazonprovider.ReturnRecord{{RMAID: "DfetchRRMA", RefundAmount: 12.34}}
	provider := &MockProvider{returnRecords: records}
	orchestrator := &Orchestrator{provider: provider, logger: slog.Default()}

	got, err := orchestrator.fetchAmazonReturns(context.Background())
	require.NoError(t, err)
	assert.Equal(t, records, got)

	provider.returnErr = errors.New("return center unavailable")
	got, err = orchestrator.fetchAmazonReturns(context.Background())
	assert.Nil(t, got)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to fetch Amazon returns")
}

func TestProcessAmazonReturnsIncludesCalendarDayAtLookbackBoundary(t *testing.T) {
	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	records := []amazonprovider.ReturnRecord{{
		OrderID:        "112-1111111-2222222",
		RMAID:          "D8ExampleRRMA",
		RefundAmount:   11.36,
		HasRefundTotal: true,
		RefundIssuedAt: &issuedAt,
		Items:          []amazonprovider.ReturnedItem{{ASIN: "B0EXAMPLE1", Name: "Insulated Sporty Cup", Price: 10.72}},
	}}
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{{
		ID: "refund-credit", Amount: 11.36, Date: toMonarchDate(issuedAt), Category: temporary,
	}}
	transactionMatcher := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})
	spl := splitter.NewSplitter(&mockCategorizer{categoryID: "kid-needs", categoryName: "Kid Needs"})
	orchestrator := &Orchestrator{
		amazonHandler: handlers.NewAmazonHandler(transactionMatcher, nil, spl, &processOrderTestMonarch{}, slog.Default()),
		logger:        slog.Default(),
	}
	result := &Result{}

	orchestrator.processAmazonReturns(context.Background(), records, transactions, NewTransactionClaims(), []categorizer.Category{{ID: "kid-needs", Name: "Kid Needs"}}, nil, Options{DryRun: true, LookbackDays: 14}, now, result)

	assert.Equal(t, 1, result.RefundProcessedCount)
	assert.Equal(t, 0, result.RefundSkippedCount)
}

func TestProcessAmazonReturnsMatchesCardPortionOfSplitTenderRefund(t *testing.T) {
	now := time.Date(2026, time.October, 13, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC)
	tenders := func(points float64) []amazonprovider.RefundTender {
		return []amazonprovider.RefundTender{
			{Date: issuedAt, Amount: 31.24, Last4: "4242", Description: "Prime Visa ****4242"},
			{Date: issuedAt, Amount: points, Description: "Amazon Visa points"},
		}
	}
	// The Return Center totals differ, but both card credits are $31.24, so the
	// two refunds are indistinguishable in the bank feed and must be grouped.
	records := []amazonprovider.ReturnRecord{
		{OrderID: "112-1111111-2222222", RMAID: "DfirstRRMA", RefundAmount: 42.39, HasRefundTotal: true, RefundIssuedAt: &issuedAt, RefundTenders: tenders(11.15), Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUPONE", Name: "Tumbler", Price: 39.99}}},
		{OrderID: "112-3333333-4444444", RMAID: "DsecondRRMA", RefundAmount: 36.24, HasRefundTotal: true, RefundIssuedAt: &issuedAt, RefundTenders: tenders(5.00), Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUPTWO", Name: "Mug", Price: 34.00}}},
	}
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{
		{ID: "refund-1", Amount: 31.24, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-2", Amount: 31.24, Date: toMonarchDate(issuedAt), Category: temporary},
	}
	transactionMatcher := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})
	spl := splitter.NewSplitter(&mockCategorizer{categoryID: "home", categoryName: "Home Spending"})
	orchestrator := &Orchestrator{
		amazonHandler: handlers.NewAmazonHandler(transactionMatcher, nil, spl, &processOrderTestMonarch{}, slog.Default()),
		logger:        slog.Default(),
		storage:       storage.NewMockRepository(),
	}
	result := &Result{}

	orchestrator.processAmazonReturns(context.Background(), records, transactions, NewTransactionClaims(), []categorizer.Category{{ID: "home", Name: "Home Spending"}}, nil, Options{LookbackDays: 14}, now, result)

	assert.Equal(t, 2, result.RefundProcessedCount)
	assert.Equal(t, 0, result.RefundSkippedCount)
}

func TestReturnFallsWithinLookbackUsesIssuedDateNotCreatedDate(t *testing.T) {
	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	createdAt := time.Date(2026, time.June, 14, 0, 0, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	record := amazonprovider.ReturnRecord{CreatedAt: createdAt, RefundIssuedAt: &issuedAt}

	assert.True(t, returnFallsWithinLookback(record, 14, now))
}

func TestProcessAmazonReturnsGroupsIndistinguishableCredits(t *testing.T) {
	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	records := []amazonprovider.ReturnRecord{
		{OrderID: "112-1111111-2222222", RMAID: "DfirstRRMA", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUPONE", Name: "Sesame Street Kids Cup", Price: 13.59}}},
		{OrderID: "112-1111111-2222222", RMAID: "DsecondRRMA", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUPTWO", Name: "Disney Kids Cup", Price: 13.59}}},
	}
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{
		{ID: "refund-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
	}
	transactionMatcher := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})
	spl := splitter.NewSplitter(&mockCategorizer{categoryID: "kid-needs", categoryName: "Kid Needs"})
	orchestrator := &Orchestrator{
		amazonHandler: handlers.NewAmazonHandler(transactionMatcher, nil, spl, &processOrderTestMonarch{}, slog.Default()),
		logger:        slog.Default(),
		storage:       storage.NewMockRepository(),
	}
	result := &Result{}

	orchestrator.processAmazonReturns(context.Background(), records, transactions, NewTransactionClaims(), []categorizer.Category{{ID: "kid-needs", Name: "Kid Needs"}}, nil, Options{LookbackDays: 14}, now, result)

	assert.Equal(t, 2, result.RefundProcessedCount)
	assert.Equal(t, 0, result.RefundSkippedCount)
	firstProcessed, err := orchestrator.storage.IsProcessed("amazon-refund:DfirstRRMA")
	require.NoError(t, err)
	assert.True(t, firstProcessed)
	secondProcessed, err := orchestrator.storage.IsProcessed("amazon-refund:DsecondRRMA")
	require.NoError(t, err)
	assert.True(t, secondProcessed)
	for _, refundID := range []string{"amazon-refund:DfirstRRMA", "amazon-refund:DsecondRRMA"} {
		associations, err := orchestrator.storage.GetOrderTransactions(refundID)
		require.NoError(t, err)
		assert.Empty(t, associations, "the indistinguishable group must not assert a credit-to-item mapping")
	}
}

func TestProcessAmazonReturnsLeavesUnmatchedRefundUntouched(t *testing.T) {
	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 10, 0, 0, 0, 0, time.UTC)
	record := amazonprovider.ReturnRecord{
		OrderID: "112-1111111-2222222", RMAID: "DunmatchedRRMA", RefundAmount: 9.99,
		HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0UNMATCHED", Name: "Unmatched item", Price: 9.99}},
	}
	handler := handlers.NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, failingRefundSplitter{}, &processOrderTestMonarch{}, slog.Default())
	orchestrator := &Orchestrator{amazonHandler: handler, logger: slog.Default()}
	result := &Result{}

	orchestrator.processAmazonReturns(context.Background(), []amazonprovider.ReturnRecord{record}, nil, NewTransactionClaims(), nil, nil, Options{DryRun: true, LookbackDays: 14}, now, result)

	assert.Equal(t, 1, result.RefundSkippedCount)
	assert.Zero(t, result.ErrorCount)
}

func TestProcessAmazonReturnsReportsCategorizationAndGroupCardinalityFailures(t *testing.T) {
	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 10, 0, 0, 0, 0, time.UTC)
	makeRecord := func(rma, asin string) amazonprovider.ReturnRecord {
		return amazonprovider.ReturnRecord{
			OrderID: "112-1111111-2222222", RMAID: rma, RefundAmount: 14.41,
			HasRefundTotal: true, RefundIssuedAt: &issuedAt,
			Items: []amazonprovider.ReturnedItem{{ASIN: asin, Name: "Returned item", Price: 14.41}},
		}
	}
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transaction := &monarch.Transaction{ID: "credit", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary}
	handler := handlers.NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, failingRefundSplitter{}, &processOrderTestMonarch{}, slog.Default())
	orchestrator := &Orchestrator{amazonHandler: handler, logger: slog.Default()}

	singleResult := &Result{}
	orchestrator.processAmazonReturns(context.Background(), []amazonprovider.ReturnRecord{makeRecord("DsingleRRMA", "B0SINGLE")}, []*monarch.Transaction{transaction}, NewTransactionClaims(), nil, nil, Options{DryRun: true, LookbackDays: 14}, now, singleResult)
	assert.Equal(t, 1, singleResult.ErrorCount)
	require.Len(t, singleResult.Errors, 1)
	assert.Contains(t, singleResult.Errors[0].Error(), "categorizer unavailable")

	groupResult := &Result{}
	records := []amazonprovider.ReturnRecord{makeRecord("DoneRRMA", "B0ONE"), makeRecord("DtwoRRMA", "B0TWO")}
	orchestrator.processAmazonReturns(context.Background(), records, []*monarch.Transaction{transaction}, NewTransactionClaims(), nil, nil, Options{DryRun: true, LookbackDays: 14}, now, groupResult)
	assert.Equal(t, 2, groupResult.RefundSkippedCount)
	assert.Zero(t, groupResult.ErrorCount)
}

func TestProcessAmazonReturnsHonorsFiltersAndNilGuards(t *testing.T) {
	now := time.Date(2026, time.July, 17, 0, 0, 0, 0, time.UTC)
	issuedAt := now.AddDate(0, 0, -30)
	record := amazonprovider.ReturnRecord{OrderID: "order", RMAID: "DfilterRRMA", RefundIssuedAt: &issuedAt}
	orchestrator := &Orchestrator{logger: slog.Default()}
	result := &Result{}

	orchestrator.processAmazonReturns(context.Background(), []amazonprovider.ReturnRecord{record}, nil, NewTransactionClaims(), nil, nil, Options{OrderID: "different", LookbackDays: 14}, now, result)
	orchestrator.processAmazonReturns(context.Background(), []amazonprovider.ReturnRecord{record}, nil, NewTransactionClaims(), nil, nil, Options{OrderID: "order", LookbackDays: 14}, now, result)
	orchestrator.processAmazonReturns(context.Background(), nil, nil, nil, nil, nil, Options{}, now, nil)

	assert.Zero(t, result.RefundProcessedCount)
	assert.Zero(t, result.RefundSkippedCount)
	assert.False(t, returnFallsWithinLookback(amazonprovider.ReturnRecord{}, 14, now))
}

func TestProcessAmazonReturnsGroupPreservesCacheSourceNeedsReviewAndThreshold(t *testing.T) {
	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	records := []amazonprovider.ReturnRecord{
		{OrderID: "112-1111111-2222222", RMAID: "D1RRMA", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{ASIN: "B0ONE", Name: "Item One", Price: 13.59}}},
		{OrderID: "112-1111111-2222222", RMAID: "D2RRMA", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{ASIN: "B0TWO", Name: "Item Two", Price: 13.59}}},
	}
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{
		{ID: "refund-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
	}

	// Build a categorizer with a 0.46 ReviewThreshold and seed a 0.60 LLM cache entry + a 0.35 LLM cache entry.
	memCache := categorizer.NewMemoryCache()
	memCache.SetEntry("item one", "Item One", "kid-needs", "Kid Needs", "gpt-6-luna", 0.60)
	memCache.SetEntry("item two", "Item Two", "kid-needs", "Kid Needs", "gpt-6-luna", 0.35)

	cat := newTestCategorizer(nil, memCache, "gpt-6-luna")
	cat.SetReviewThreshold(0.46)
	spl := splitter.NewSplitter(cat)
	transactionMatcher := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})

	orchestrator := &Orchestrator{
		amazonHandler: handlers.NewAmazonHandler(transactionMatcher, nil, spl, &processOrderTestMonarch{}, slog.Default()),
		syncMeta:      handlers.SyncMetadataConfig{ReviewThreshold: 0.46},
		logger:        slog.Default(),
		storage:       storage.NewMockRepository(),
	}
	result := &Result{ReviewThreshold: 0.46}

	orchestrator.processAmazonReturns(context.Background(), records, transactions, NewTransactionClaims(), []categorizer.Category{{ID: "kid-needs", Name: "Kid Needs"}}, nil, Options{DryRun: true, LookbackDays: 14}, now, result)

	assert.Equal(t, 2, result.RefundProcessedCount)
	assert.Equal(t, 2, result.Sources.Cache)
	// Only Item Two (0.35 < 0.46) is low confidence; Item One (0.60 >= 0.46) is not.
	assert.Equal(t, 1, result.Sources.LowConfidence)
	require.Len(t, result.OrderReports, 1)
	assert.Equal(t, 0.46, result.OrderReports[0].ReviewThreshold)
}

// A refund gives up its earlier credit only once its new match is saved.
func TestProcessAmazonReturnsReleasesEarlierCreditOnlyWhenSaved(t *testing.T) {
	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		count   int
		saveErr error
	}{{1, nil}, {2, nil}, {1, errors.New("disk full")}, {2, errors.New("disk full")}} {
		var records []amazonprovider.ReturnRecord
		var transactions []*monarch.Transaction
		claims := NewTransactionClaims()
		repo := storage.NewMockRepository()
		repo.SaveRecordErr = tt.saveErr
		for _, id := range []string{"1", "2"}[:tt.count] {
			records = append(records, amazonprovider.ReturnRecord{
				OrderID: "112-1111111-2222222", RMAID: "RMA" + id, RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
				Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUP", Name: "Cup", Price: 13.59}},
			})
			transactions = append(transactions, &monarch.Transaction{
				ID: "new-" + id, Amount: 14.41, Date: toMonarchDate(issuedAt), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"},
			})
			claims.claim("amazon-refund:RMA"+id, "earlier-"+id)
		}
		spl := splitter.NewSplitter(&mockCategorizer{categoryID: "kid-needs", categoryName: "Kid Needs"})
		orchestrator := &Orchestrator{
			amazonHandler: handlers.NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, spl, &processOrderTestMonarch{}, slog.Default()),
			logger:        slog.Default(), storage: repo, claims: claims,
		}
		result := &Result{}
		orchestrator.processAmazonReturns(context.Background(), records, transactions, claims, []categorizer.Category{{ID: "kid-needs", Name: "Kid Needs"}}, nil, Options{LookbackDays: 14, Force: true}, now, result)
		if tt.saveErr != nil {
			require.Equal(t, 0, result.RefundProcessedCount)
			require.Equal(t, 1, result.ErrorCount)
			require.Len(t, result.OrderReports, 1)
			assert.Equal(t, OutcomeError, result.OrderReports[0].Outcome)
		} else {
			require.Equal(t, tt.count, result.RefundProcessedCount)
			assert.Equal(t, 0, result.ErrorCount)
		}
		used := claims.usedFor()
		for _, id := range []string{"1", "2"}[:tt.count] {
			assert.Equal(t, tt.saveErr != nil, used["earlier-"+id])
			assert.True(t, used["new-"+id])
		}
	}
}

// Persisted processing_records.match_confidence stays 0 across normal orders,
// single Amazon returns, and grouped Amazon refunds now that the constant
// confidence parameter is removed from recordSuccessWithResult.
func TestRecordSuccessWithResult_PersistsZeroMatchConfidence(t *testing.T) {
	testenv.Isolate(t)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "confidence.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	runID, err := store.StartSyncRun("amazon", 14, false)
	require.NoError(t, err)

	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 10, 0, 0, 0, 0, time.UTC)
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	spl := splitter.NewSplitter(&mockCategorizer{categoryID: "kid-needs", categoryName: "Kid Needs"})
	orch := &Orchestrator{
		runID:         runID,
		storage:       store,
		matcher:       matcher.NewMatcher(matcher.DefaultConfig()),
		splitter:      spl,
		simpleHandler: handlers.NewSimpleHandler(matcher.NewMatcher(matcher.DefaultConfig()), spl, &processOrderTestMonarch{}, slog.Default()),
		amazonHandler: handlers.NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, spl, &processOrderTestMonarch{}, slog.Default()),
		logger:        slog.Default(),
		now:           func() time.Time { return now },
	}

	// 1. Normal order path (orchestrator.go -> recordSuccessWithResult).
	normalOrder := &mockSimpleOrder{
		id:           "ORD-CONF-NORMAL",
		date:         issuedAt,
		total:        25.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&mockOrderItem{name: "Coffee", price: 25.00, quantity: 1}},
	}
	normalTxn := &monarch.Transaction{ID: "txn-normal", Amount: -25.00, Date: toMonarchDate(issuedAt)}
	processed, skipped, _, err := orch.handleResult(
		normalOrder,
		&handlers.ProcessResult{
			Processed:    true,
			Transaction:  normalTxn,
			CategoryID:   "kid-needs",
			CategoryName: "Kid Needs",
		},
		nil,
		nil,
		Options{LookbackDays: 14},
	)
	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)

	// 2. Single Amazon return path (amazon_returns.go -> recordSuccessWithResult)
	// and 3. Grouped Amazon refund path (processAmazonRefundGroup -> recordSuccessWithResult).
	returnRecords := []amazonprovider.ReturnRecord{
		{
			OrderID: "112-1111111-2222222", RMAID: "DsingleConf", RefundAmount: 11.36,
			HasRefundTotal: true, RefundIssuedAt: &issuedAt,
			Items: []amazonprovider.ReturnedItem{{ASIN: "B0SINGLE", Name: "Bottle", Price: 11.36}},
		},
		{
			OrderID: "112-3333333-4444444", RMAID: "DgroupConf1", RefundAmount: 14.41,
			HasRefundTotal: true, RefundIssuedAt: &issuedAt,
			Items: []amazonprovider.ReturnedItem{{ASIN: "B0GRP1", Name: "Cup One", Price: 14.41}},
		},
		{
			OrderID: "112-5555555-6666666", RMAID: "DgroupConf2", RefundAmount: 14.41,
			HasRefundTotal: true, RefundIssuedAt: &issuedAt,
			Items: []amazonprovider.ReturnedItem{{ASIN: "B0GRP2", Name: "Cup Two", Price: 14.41}},
		},
	}
	refundTxns := []*monarch.Transaction{
		{ID: "refund-single", Amount: 11.36, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-grp-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-grp-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
	}
	res := &Result{}
	orch.processAmazonReturns(
		context.Background(),
		returnRecords,
		refundTxns,
		NewTransactionClaims(),
		[]categorizer.Category{{ID: "kid-needs", Name: "Kid Needs"}},
		nil,
		Options{LookbackDays: 14},
		now,
		res,
	)
	require.Equal(t, 3, res.RefundProcessedCount)
	require.Zero(t, res.ErrorCount)

	for _, id := range []string{
		"ORD-CONF-NORMAL",
		"amazon-refund:DsingleConf",
		"amazon-refund:DgroupConf1",
		"amazon-refund:DgroupConf2",
	} {
		rec, getErr := store.GetRecord(id)
		require.NoError(t, getErr, "order_id=%s", id)
		require.NotNil(t, rec, "order_id=%s", id)
		assert.Equal(t, "success", rec.Status, "order_id=%s", id)
		assert.Zero(t, rec.MatchConfidence, "newly recorded order %s must persist 0 match_confidence", id)
	}
}

type selectiveIsProcessedRepo struct {
	*storage.MockRepository
	errByID map[string]error
}

func (r *selectiveIsProcessedRepo) IsProcessed(orderID string) (bool, error) {
	if err, ok := r.errByID[orderID]; ok {
		r.IsProcessedCalled = true
		return false, err
	}
	return r.MockRepository.IsProcessed(orderID)
}

func TestProcessAmazonReturns_IsProcessedError(t *testing.T) {
	testenv.Isolate(t)

	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 10, 0, 0, 0, 0, time.UTC)
	dedupErr := errors.New("sqlite read error")
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	catList := []categorizer.Category{{ID: "home", Name: "Home Spending"}}

	makeRecord := func(orderID, rma, asin, name string) amazonprovider.ReturnRecord {
		return amazonprovider.ReturnRecord{
			OrderID:        orderID,
			RMAID:          rma,
			RefundAmount:   14.41,
			HasRefundTotal: true,
			RefundIssuedAt: &issuedAt,
			Items:          []amazonprovider.ReturnedItem{{ASIN: asin, Name: name, Price: 14.41}},
		}
	}

	newOrch := func(repo storage.Repository, hm *stubHandlerMonarch) *Orchestrator {
		m := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})
		spl := splitter.NewSplitter(&mockCategorizer{categoryID: "home", categoryName: "Home Spending"})
		return &Orchestrator{
			amazonHandler: handlers.NewAmazonHandler(m, nil, spl, hm, slog.Default()),
			logger:        slog.Default(),
			storage:       repo,
		}
	}

	t.Run("previously processed refund fails closed without clobbering record or credit ownership", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:       "amazon-refund:RMA1",
			Provider:      "Amazon",
			TransactionID: "orig-credit",
			OrderDate:     issuedAt,
			ProcessedAt:   issuedAt,
			OrderTotal:    14.41,
			Status:        "success",
		}))
		repo.SaveRecordCalled = false
		repo.IsProcessedErr = dedupErr

		claims := NewTransactionClaims()
		claims.claim("amazon-refund:RMA1", "orig-credit")

		hm := &stubHandlerMonarch{}
		orch := newOrch(repo, hm)
		transactions := []*monarch.Transaction{
			{ID: "unclaimed-credit", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
		}
		records := []amazonprovider.ReturnRecord{
			makeRecord("112-1111111-2222222", "RMA1", "B0ONE", "Returned Mug"),
		}
		result := &Result{}

		orch.processAmazonReturns(context.Background(), records, transactions, claims, catList, nil, Options{LookbackDays: 14}, now, result)

		assert.Equal(t, 1, result.ErrorCount)
		assert.Equal(t, 0, result.RefundProcessedCount)
		assert.Equal(t, 0, result.RefundSkippedCount)
		require.Len(t, result.Errors, 1)
		assert.ErrorIs(t, result.Errors[0], dedupErr)
		assert.Empty(t, hm.updatedTxnID)
		assert.Nil(t, hm.updatedParam)
		assert.Empty(t, hm.updatedSplit)
		assert.True(t, claims.owners["orig-credit"]["amazon-refund:RMA1"])
		assert.Empty(t, claims.owners["unclaimed-credit"])

		assert.False(t, repo.SaveRecordCalled, "dedup read error must not call SaveRecord")
		rec, err := repo.GetRecord("amazon-refund:RMA1")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "success", rec.Status, "dedup read error must preserve the success record")
		attempts, err := repo.GetAttemptsByOrderID("amazon-refund:RMA1")
		require.NoError(t, err)
		assert.Len(t, attempts, 1, "dedup read error must not append a processing_attempts row")

		require.Len(t, result.OrderReports, 1)
		assert.Equal(t, OutcomeError, result.OrderReports[0].Outcome)
		assert.Equal(t, "112-1111111-2222222", result.OrderReports[0].OrderID)
		assert.Contains(t, result.OrderReports[0].Reason, "check processing status")
	})

	for _, tc := range []struct {
		name    string
		records []amazonprovider.ReturnRecord
	}{
		{
			name: "same-amount refund group skips sibling when IsProcessed fails on first member",
			records: []amazonprovider.ReturnRecord{
				makeRecord("112-1111111-2222222", "RMA1", "B0ONE", "Item One"),
				makeRecord("112-3333333-4444444", "RMA2", "B0TWO", "Item Two"),
			},
		},
		{
			name: "same-amount refund group skips earlier member when IsProcessed fails on second member",
			records: []amazonprovider.ReturnRecord{
				makeRecord("112-3333333-4444444", "RMA2", "B0TWO", "Item Two"),
				makeRecord("112-1111111-2222222", "RMA1", "B0ONE", "Item One"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &selectiveIsProcessedRepo{
				MockRepository: storage.NewMockRepository(),
				errByID:        map[string]error{"amazon-refund:RMA1": dedupErr},
			}
			claims := NewTransactionClaims()
			hm := &stubHandlerMonarch{}
			orch := newOrch(repo, hm)
			transactions := []*monarch.Transaction{
				{ID: "lone-credit", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
			}
			result := &Result{}

			orch.processAmazonReturns(context.Background(), tc.records, transactions, claims, catList, nil, Options{LookbackDays: 14}, now, result)

			assert.Equal(t, 1, result.ErrorCount)
			assert.Equal(t, 1, result.RefundSkippedCount)
			assert.Equal(t, 0, result.RefundProcessedCount)
			require.Len(t, result.Errors, 1)
			assert.ErrorIs(t, result.Errors[0], dedupErr)
			assert.Empty(t, hm.updatedTxnID)
			assert.Nil(t, hm.updatedParam)
			assert.Empty(t, hm.updatedSplit)
			assert.Empty(t, claims.owners["lone-credit"])

			require.Len(t, result.OrderReports, 2)
			byOrder := make(map[string]OrderReport, len(result.OrderReports))
			for _, rep := range result.OrderReports {
				byOrder[rep.OrderID] = rep
			}
			errRep := byOrder["112-1111111-2222222"]
			assert.Equal(t, OutcomeError, errRep.Outcome)
			assert.Contains(t, errRep.Reason, "check processing status")

			skipRep := byOrder["112-3333333-4444444"]
			assert.Equal(t, OutcomeSkipped, skipRep.Outcome)
			assert.Equal(t, "same-amount refund group incomplete after dedup read error", skipRep.Reason)
		})
	}
}

func TestProcessAmazonReturns_DryRunErrorDoesNotWriteFailedRecord(t *testing.T) {
	testenv.Isolate(t)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "dry_err.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 10, 0, 0, 0, 0, time.UTC)
	record := amazonprovider.ReturnRecord{
		OrderID: "112-1111111-2222222", RMAID: "DdryErrRMA", RefundAmount: 14.41,
		HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0DRYERR", Name: "Bottle", Price: 14.41}},
	}
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	tx := &monarch.Transaction{ID: "credit-dry", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary}
	handler := handlers.NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, failingRefundSplitter{}, &processOrderTestMonarch{}, slog.Default())
	orch := &Orchestrator{amazonHandler: handler, logger: slog.Default(), storage: store}
	result := &Result{}

	orch.processAmazonReturns(context.Background(), []amazonprovider.ReturnRecord{record}, []*monarch.Transaction{tx}, NewTransactionClaims(), nil, nil, Options{DryRun: true, LookbackDays: 14}, now, result)

	assert.Equal(t, 1, result.ErrorCount)
	stored, err := store.GetRecord("amazon-refund:DdryErrRMA")
	require.NoError(t, err)
	assert.Nil(t, stored, "dry-run must never write a failed processing_records row")
}

func TestProcessAmazonReturns_RefundGroupPartialFailureRetryAndUndo(t *testing.T) {
	testenv.Isolate(t)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "grp_retry.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	runID, err := store.StartSyncRun("Amazon", 14, false)
	require.NoError(t, err)

	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	records := []amazonprovider.ReturnRecord{
		{OrderID: "112-1111111-2222222", RMAID: "Dgrp1", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{ASIN: "B0GRP1", Name: "Cup One", Price: 14.41}}},
		{OrderID: "112-1111111-2222222", RMAID: "Dgrp2", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{ASIN: "B0GRP2", Name: "Cup Two", Price: 14.41}}},
	}
	tempCat := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	kidCat := &monarch.TransactionCategory{ID: "kid-needs", Name: "Kid Needs"}
	txMap := map[string]*monarch.Transaction{
		"refund-1": {ID: "refund-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: tempCat},
		"refund-2": {ID: "refund-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: tempCat},
	}
	txSvc := &failingMonarchTxService{
		integTxService: &integTxService{
			categories: []*monarch.TransactionCategory{tempCat, kidCat},
			splits:     map[string][]*monarch.TransactionSplit{},
			txns:       txMap,
		},
		updateErrByID: map[string]error{"refund-2": errors.New("monarch 502")},
	}
	mClient := &monarch.Client{Transactions: txSvc}
	mAdapter := clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{})
	spl := splitter.NewSplitter(&mockCategorizer{categoryID: "kid-needs", categoryName: "Kid Needs"})
	orch := &Orchestrator{
		runID:         runID,
		storage:       store,
		amazonHandler: handlers.NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, spl, mAdapter, slog.Default()),
		logger:        slog.Default(),
	}
	orch.syncMeta.RecordSnapshot = orch.recordTransactionSnapshot
	orch.applySyncMetadataConfig()

	// Run 1: refund-1 updates, refund-2 fails.
	res1 := &Result{}
	orch.processAmazonReturns(context.Background(), records, []*monarch.Transaction{txMap["refund-1"], txMap["refund-2"]}, NewTransactionClaims(), []categorizer.Category{{ID: "kid-needs", Name: "Kid Needs"}}, []*monarch.TransactionCategory{tempCat, kidCat}, Options{LookbackDays: 14}, now, res1)
	assert.Equal(t, 1, res1.ErrorCount)
	assert.Equal(t, 0, res1.RefundProcessedCount)
	assert.Equal(t, "kid-needs", txMap["refund-1"].Category.ID)
	assert.Equal(t, "temp-amazon", txMap["refund-2"].Category.ID)
	isProcessed1, err := store.IsProcessed("amazon-refund:Dgrp1")
	require.NoError(t, err)
	assert.False(t, isProcessed1)
	isProcessed2, err := store.IsProcessed("amazon-refund:Dgrp2")
	require.NoError(t, err)
	assert.False(t, isProcessed2)

	// Group failure records metadata so the group stays traceable before retry.
	for _, id := range []string{"amazon-refund:Dgrp1", "amazon-refund:Dgrp2"} {
		rec, getErr := store.GetRecord(id)
		require.NoError(t, getErr)
		require.NotNil(t, rec)
		assert.Equal(t, "failed", rec.Status)
		assert.Contains(t, rec.MatchDiagnosticsJSON, "amazon-refund-group:")
	}

	// Run 2: Monarch recovers; retry must complete refund-2 without rewriting refund-1.
	txSvc.updateErrByID = nil
	txSvc.calls = nil
	res2 := &Result{}
	orch.processAmazonReturns(context.Background(), records, []*monarch.Transaction{txMap["refund-1"], txMap["refund-2"]}, NewTransactionClaims(), []categorizer.Category{{ID: "kid-needs", Name: "Kid Needs"}}, []*monarch.TransactionCategory{tempCat, kidCat}, Options{LookbackDays: 14}, now, res2)
	assert.Equal(t, 0, res2.ErrorCount)
	assert.Equal(t, 2, res2.RefundProcessedCount)
	assert.Equal(t, 0, res2.RefundSkippedCount)
	assert.Equal(t, "kid-needs", txMap["refund-1"].Category.ID)
	assert.Equal(t, "kid-needs", txMap["refund-2"].Category.ID)
	assert.Equal(t, []string{"update:refund-2"}, txSvc.calls, "already-written refund-1 must not be rewritten on retry")

	// Undo after Run 2 restores BOTH transactions to [TEMP] Amazon using original snapshots.
	undoSvc := &undo.Service{Monarch: mAdapter, Store: store}
	plan, err := undoSvc.Plan(context.Background(), undo.Options{OrderID: "amazon-refund:Dgrp1"})
	require.NoError(t, err)
	applyRes, err := undoSvc.Apply(context.Background(), plan)
	require.NoError(t, err)
	assert.Equal(t, 2, applyRes.TransactionsRestored)
	assert.Equal(t, "temp-amazon", txMap["refund-1"].Category.ID)
	assert.Equal(t, "", txMap["refund-1"].Notes)
	assert.Equal(t, "temp-amazon", txMap["refund-2"].Category.ID)
	assert.Equal(t, "", txMap["refund-2"].Notes)
	isProcessed1, err = store.IsProcessed("amazon-refund:Dgrp1")
	require.NoError(t, err)
	assert.False(t, isProcessed1)
	isProcessed2, err = store.IsProcessed("amazon-refund:Dgrp2")
	require.NoError(t, err)
	assert.False(t, isProcessed2)
}
