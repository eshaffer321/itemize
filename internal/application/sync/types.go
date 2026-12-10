package sync

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// ProgressUpdate represents a progress update during sync
type ProgressUpdate struct {
	Phase           string // "fetching_orders", "processing_orders"
	TotalOrders     int
	ProcessedOrders int
	SkippedOrders   int
	ErroredOrders   int
}

// ProgressCallback is called to report progress during sync
type ProgressCallback func(update ProgressUpdate)

// Options holds sync configuration
type Options struct {
	DryRun           bool
	LookbackDays     int
	MaxOrders        int
	Force            bool
	Verbose          bool
	OrderID          string             // If set, only process this specific order (for testing)
	Claims           *TransactionClaims // Optional: share with the runs of a retailer's other accounts
	ProgressCallback ProgressCallback   // Optional callback for progress updates
	FetchCallback    func(FetchSummary) // Optional callback fired once orders & Monarch data are loaded
	OrderCallback    func(OrderReport)  // Optional callback fired as each order/refund finishes

	// Reviewer, when set, is consulted before each categorization is written
	// to Monarch (interactive review). It is supplied by the CLI so this
	// package never touches terminal I/O. Orders are processed sequentially,
	// so prompts never interleave.
	Reviewer handlers.ReviewFunc
	// ReviewLow limits review to orders with an LLM item below
	// LowConfidenceThreshold (requires Reviewer).
	ReviewLow bool
	// Owner optionally assigns a Monarch household owner (display name, email,
	// user ID, or "Shared") to matched transactions and splits.
	Owner string
	// Account optionally records the provider account name (e.g. "wife", "default")
	// when tracking unmatched orders for multi-account providers.
	Account string
}

// Result holds sync results
type Result struct {
	RunID                int64
	ProcessedCount       int
	SkippedCount         int // Includes PendingCount and UnmatchedCount for backwards compatibility with storage/API/telemetry
	PendingCount         int
	UnmatchedCount       int
	RefundProcessedCount int
	RefundSkippedCount   int
	ErrorCount           int
	Errors               []error
	NonOrderErrors       []error
	FetchSummary         FetchSummary
	Sources              SourceCounts
	ReviewThreshold      float64
	OrderReports         []OrderReport
	// Quit is true when the user ended interactive review early.
	Quit bool
}

// monarchTagClient resolves and creates Monarch household transaction tags.
type monarchTagClient interface {
	ListTags(ctx context.Context) ([]*monarch.Tag, error)
	CreateTag(ctx context.Context, name, color string) (*monarch.Tag, error)
}

// monarchHouseholdClient resolves Monarch household members.
type monarchHouseholdClient interface {
	GetHousehold(ctx context.Context) (*monarch.Household, error)
}

// Orchestrator runs the sync process
type Orchestrator struct {
	provider        providers.OrderProvider
	clients         *clients.Clients
	splitter        *splitter.Splitter
	matcher         *matcher.Matcher
	consolidator    *Consolidator
	amazonHandler   *handlers.AmazonHandler
	walmartHandler  *handlers.WalmartHandler
	simpleHandler   *handlers.SimpleHandler
	tagClient       monarchTagClient
	householdClient monarchHouseholdClient
	syncMeta        handlers.SyncMetadataConfig
	// reconciliationClient resolves pending transaction IDs to their posted
	// replacements and reapplies cached categorization without another LLM call.
	reconciliationClient transactionReconciliationClient
	storage              storage.Repository // Interface instead of concrete type
	logger               *slog.Logger
	runID                int64              // Current sync run ID for API logging
	claims               *TransactionClaims // transaction ownership during Run
	quit                 bool               // set when the user quits interactive review
	now                  func() time.Time
	// skippedSplits holds the transactions that this run reserved only because an
	// order was skipped on them. The order that split them can still recover them.
	skippedSplits map[string]bool
}

// NewOrchestrator creates a new sync orchestrator
func NewOrchestrator(
	provider providers.OrderProvider,
	serviceClients *clients.Clients,
	store storage.Repository,
	logger *slog.Logger,
) *Orchestrator {
	// Create splitter with categorizer from clients (if available)
	var spl *splitter.Splitter
	if serviceClients != nil && serviceClients.Categorizer != nil {
		spl = splitter.NewSplitter(serviceClients.Categorizer)
		if serviceClients.IncludeOrderLinks != nil {
			spl.SetIncludeOrderLinks(*serviceClients.IncludeOrderLinks)
		}
	}

	// Create matcher with standard config (reused across all orders)
	matcherConfig := matcher.Config{
		AmountTolerance: 0.01,
		DateTolerance:   5,
	}
	transactionMatcher := matcher.NewMatcher(matcherConfig)

	// Create consolidator (if clients available)
	var consolidator *Consolidator
	if serviceClients != nil && serviceClients.Monarch != nil {
		consolidator = NewConsolidator(serviceClients.Monarch, logger, store, 0)
	}

	var syncMeta handlers.SyncMetadataConfig
	if serviceClients != nil {
		syncMeta.ReviewLowConfidence = serviceClients.ReviewLowConfidence
		if serviceClients.ReviewThreshold > 0 {
			syncMeta.ReviewThreshold = serviceClients.ReviewThreshold
		} else if serviceClients.Categorizer != nil {
			syncMeta.ReviewThreshold = serviceClients.Categorizer.ReviewThreshold()
		}
	}

	orch := &Orchestrator{
		provider:     provider,
		clients:      serviceClients,
		splitter:     spl,
		matcher:      transactionMatcher,
		consolidator: consolidator,
		syncMeta:     syncMeta,
		storage:      store,
		logger:       logger,
	}

	if serviceClients != nil && serviceClients.Monarch != nil {
		mAdapter := clients.NewMonarchAdapter(serviceClients.Monarch, clients.MonarchAdapterOptions{
			Logger:      logger,
			RetryPolicy: syncMonarchRetryPolicy(),
			OnCall:      orch.logMonarchAPICall,
		})
		orch.tagClient = mAdapter
		orch.householdClient = mAdapter
		orch.reconciliationClient = mAdapter

		if spl != nil && consolidator != nil {
			orch.amazonHandler = handlers.NewAmazonHandler(
				transactionMatcher,
				&consolidatorAdapter{consolidator},
				&splitterAdapter{spl},
				mAdapter,
				logger,
			)
			orch.walmartHandler = handlers.NewWalmartHandler(
				transactionMatcher,
				&consolidatorAdapter{consolidator},
				&splitterAdapter{spl},
				mAdapter,
				logger,
			)
		}
		if spl != nil {
			orch.simpleHandler = handlers.NewSimpleHandler(
				transactionMatcher,
				&splitterAdapter{spl},
				mAdapter,
				logger,
			)
		}
	}
	if store != nil {
		orch.syncMeta.RecordSnapshot = orch.recordTransactionSnapshot
	}
	orch.applySyncMetadataConfig()
	return orch
}

func (o *Orchestrator) reviewThreshold() float64 {
	if o != nil {
		if o.syncMeta.ReviewThreshold > 0 {
			return o.syncMeta.ReviewThreshold
		}
		if o.clients != nil && o.clients.Categorizer != nil {
			if t := o.clients.Categorizer.ReviewThreshold(); t > 0 {
				return t
			}
		}
	}
	return LowConfidenceThreshold
}

func (o *Orchestrator) recordTransactionSnapshot(ctx context.Context, data handlers.TransactionSnapshotData) error {
	if o == nil || o.storage == nil || auditDryRun(ctx) {
		return nil
	}
	orderID := auditOrderID(ctx)
	if orderID == "" {
		orderID = strings.TrimSuffix(data.OrderID, "#refund")
	}
	role := data.Role
	if role == "" {
		if strings.HasSuffix(data.OrderID, "#refund") ||
			strings.HasPrefix(orderID, "amazon-refund:") ||
			strings.HasPrefix(orderID, "amazon-refund-group:") ||
			data.OrderID == "amazon-refund-group" {
			role = storage.SnapshotRoleRefund
		} else {
			role = storage.SnapshotRoleMatched
		}
	}
	data.OrderID = orderID
	data.Role = role
	return o.storage.SaveTransactionSnapshot(snapshotFromHandlerData(o.runID, data, false))
}

func snapshotFromHandlerData(runID int64, data handlers.TransactionSnapshotData, wasConsolidated bool) *storage.TransactionSnapshot {
	tagIDs := data.OriginalTagIDs
	if tagIDs == nil {
		tagIDs = []string{}
	}
	return &storage.TransactionSnapshot{
		RunID:                runID,
		OrderID:              data.OrderID,
		TransactionID:        data.TransactionID,
		Role:                 data.Role,
		WasSplit:             data.WasSplit,
		WasConsolidated:      wasConsolidated,
		OriginalAmount:       data.OriginalAmount,
		OriginalDate:         data.OriginalDate,
		OriginalAccountID:    data.OriginalAccountID,
		OriginalMerchantName: data.OriginalMerchantName,
		OriginalCategoryID:   data.OriginalCategoryID,
		OriginalCategoryName: data.OriginalCategoryName,
		OriginalNotes:        data.OriginalNotes,
		OriginalNeedsReview:  data.OriginalNeedsReview,
		OriginalTagIDs:       tagIDs,
		OriginalOwnerUserID:  data.OriginalOwnerUserID,
		OwnerModified:        data.OwnerModified,
	}
}

func (o *Orchestrator) applySyncMetadataConfig() {
	if o.amazonHandler != nil {
		o.amazonHandler.SetSyncMetadata(o.syncMeta)
	}
	if o.walmartHandler != nil {
		o.walmartHandler.SetSyncMetadata(o.syncMeta)
	}
	if o.simpleHandler != nil {
		o.simpleHandler.SetSyncMetadata(o.syncMeta)
	}
}

// consolidatorAdapter wraps Consolidator to implement handlers.TransactionConsolidator
type consolidatorAdapter struct {
	consolidator *Consolidator
}

func (a *consolidatorAdapter) ConsolidateTransactions(ctx context.Context, transactions []*monarch.Transaction, order providers.Order, dryRun bool) (*handlers.ConsolidationResult, error) {
	result, err := a.consolidator.ConsolidateTransactions(ctx, transactions, order, dryRun)
	if err != nil {
		return nil, err
	}
	return &handlers.ConsolidationResult{
		ConsolidatedTransaction: result.ConsolidatedTransaction,
		FailedDeletions:         result.FailedDeletions,
	}, nil
}

// splitterAdapter wraps splitter.Splitter to implement handlers.CategorySplitter
type splitterAdapter struct {
	splitter *splitter.Splitter
}

func (a *splitterAdapter) CreateSplits(ctx context.Context, order providers.Order, transaction *monarch.Transaction, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory) ([]*monarch.TransactionSplit, error) {
	return a.splitter.CreateSplits(ctx, order, transaction, catCategories, monarchCategories)
}

func (a *splitterAdapter) GetSingleCategoryInfo(ctx context.Context, order providers.Order, categories []categorizer.Category) (string, string, error) {
	return a.splitter.GetSingleCategoryInfo(ctx, order, categories)
}

func (a *splitterAdapter) SplitOrder(ctx context.Context, order providers.Order, transaction *monarch.Transaction, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory) (*splitter.SplitResult, error) {
	return a.splitter.SplitOrder(ctx, order, transaction, catCategories, monarchCategories)
}

func (a *splitterAdapter) BuildSplitResult(order providers.Order, transaction *monarch.Transaction, items []categorizer.Item, categorizations []categorizer.ItemCategorization) (*splitter.SplitResult, error) {
	return a.splitter.BuildSplitResult(order, transaction, items, categorizations)
}

func (a *splitterAdapter) IncludeOrderLinks() bool {
	return a.splitter.IncludeOrderLinks()
}

func syncMonarchRetryPolicy() clients.MonarchRetryPolicy {
	return clients.MonarchRetryPolicy{
		UpdateTransaction:  2,
		SetTransactionTags: 2,
		ListTags:           2,
		CreateTag:          2,
		GetHousehold:       2,
	}
}

func (o *Orchestrator) logMonarchAPICall(ctx context.Context, event clients.MonarchCallEvent) {
	if o == nil || o.storage == nil {
		return
	}
	// Tags.List and Household.Get are recorded in provider_fetch_logs rather than api_calls.
	switch event.Method {
	case "Transactions.Update",
		"Transactions.Get",
		"Transactions.GetSplits",
		"Transactions.UpdateSplits",
		"Tags.SetTransactionTags",
		"Tags.Create":
	default:
		return
	}

	requestJSON, _ := json.Marshal(event.Request)
	responseJSON, _ := json.Marshal(event.Response)
	errText := ""
	if event.Err != nil {
		errText = event.Err.Error()
	}

	call := &storage.APICall{
		RunID:         o.runID,
		OrderID:       auditOrderID(ctx),
		TransactionID: event.TransactionID,
		Phase:         event.Phase,
		Method:        event.Method,
		RequestJSON:   string(requestJSON),
		ResponseJSON:  string(responseJSON),
		Error:         errText,
		DurationMs:    event.Duration.Milliseconds(),
		DryRun:        auditDryRun(ctx),
	}
	if err := o.storage.LogAPICall(call); err != nil && o.logger != nil {
		o.logger.Warn("Failed to log Monarch API call",
			"order_id", call.OrderID,
			"transaction_id", event.TransactionID,
			"method", event.Method,
			"error", err)
	}
}

type auditContextKey string

const (
	auditOrderIDKey auditContextKey = "order_id"
	auditDryRunKey  auditContextKey = "dry_run"
)

func withAuditContext(ctx context.Context, orderID string, dryRun bool) context.Context {
	ctx = context.WithValue(ctx, auditOrderIDKey, orderID)
	return context.WithValue(ctx, auditDryRunKey, dryRun)
}

func auditOrderID(ctx context.Context) string {
	if value, ok := ctx.Value(auditOrderIDKey).(string); ok {
		return value
	}
	return ""
}

func auditDryRun(ctx context.Context) bool {
	if value, ok := ctx.Value(auditDryRunKey).(bool); ok {
		return value
	}
	return false
}

// ledgerStorageAdapter wraps storage.Repository to implement handlers.LedgerStorage
type ledgerStorageAdapter struct {
	repo storage.Repository
}

func (a *ledgerStorageAdapter) SaveLedger(ledger *handlers.LedgerData, syncRunID int64) error {
	if a.repo == nil {
		return nil
	}

	// Convert handlers.LedgerData to storage.OrderLedger
	orderLedger := &storage.OrderLedger{
		OrderID:            ledger.OrderID,
		SyncRunID:          syncRunID,
		Provider:           ledger.Provider,
		LedgerJSON:         ledger.RawJSON,
		TotalCharged:       ledger.TotalCharged,
		ChargeCount:        ledger.ChargeCount,
		PaymentMethodTypes: ledger.PaymentMethodTypes,
		HasRefunds:         ledger.HasRefunds,
		IsValid:            ledger.IsValid,
		ValidationNotes:    ledger.ValidationNotes,
	}

	// Determine ledger state
	if ledger.ChargeCount == 0 {
		orderLedger.LedgerState = storage.LedgerStatePending
	} else if ledger.HasRefunds {
		orderLedger.LedgerState = storage.LedgerStatePartialRefund
	} else {
		orderLedger.LedgerState = storage.LedgerStateCharged
	}

	// Convert payment methods to charges
	chargeSeq := 0
	for _, pm := range ledger.PaymentMethods {
		for i, charge := range pm.FinalCharges {
			chargeSeq++
			chargeType := "payment"
			if charge < 0 {
				chargeType = "refund"
			}
			ledgerCharge := storage.LedgerCharge{
				OrderID:        ledger.OrderID,
				SyncRunID:      syncRunID,
				ChargeSequence: chargeSeq,
				ChargeAmount:   charge,
				ChargeType:     chargeType,
				PaymentMethod:  pm.PaymentType,
				CardType:       pm.CardType,
				CardLastFour:   pm.CardLastFour,
			}
			// Add charged date if available (parallel array to FinalCharges)
			if i < len(pm.ChargedDates) {
				ledgerCharge.ChargedAt = pm.ChargedDates[i]
			}
			orderLedger.Charges = append(orderLedger.Charges, ledgerCharge)
		}
	}

	return a.repo.SaveLedger(orderLedger)
}
