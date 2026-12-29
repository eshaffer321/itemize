package storage

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// MockRepository is an in-memory implementation of Repository for testing.
// It stores all data in maps and slices, making tests fast and isolated.
type MockRepository struct {
	records         map[string]*ProcessingRecord
	attempts        map[string][]ProcessingAttempt
	orderTxns       map[string][]OrderTransaction
	syncRuns        map[int64]*mockSyncRun
	apiCalls        []APICall
	ledgers         map[string][]*OrderLedger        // Keyed by order_id
	ledgerCharges   map[int64][]LedgerCharge         // Keyed by ledger_id
	categoryCache   map[string]CategoryCacheEntry    // Keyed by cache_key
	snapshots       map[string][]TransactionSnapshot // Keyed by order_id
	unmatchedOrders map[string]UnmatchedOrder        // Keyed by order_id
	nextRunID       int64
	nextLedgerID    int64
	nextChargeID    int64

	// Hooks for test assertions
	SaveRecordCalled   bool
	LastSavedRecord    *ProcessingRecord
	GetRecordCalled    bool
	IsProcessedCalled  bool
	StartSyncRunCalled bool
	LogAPICallCalled   bool
	SaveLedgerCalled   bool
	LastSavedLedger    *OrderLedger
	ProviderFetches    []ProviderFetchLog

	// Error injection for testing error paths
	SaveRecordErr               error
	ReplaceOrderTransactionsErr error
	GetRecordErr                error
	IsProcessedErr              error
	GetStatsErr                 error
	StartSyncRunErr             error
	CompleteSyncRunErr          error
	LogAPICallErr               error
	SaveLedgerErr               error
}

type mockSyncRun struct {
	id           int64
	provider     string
	startedAt    string
	completedAt  string
	lookbackDays int
	dryRun       bool
	ordersFound  int
	processed    int
	skipped      int
	errors       int
	completed    bool
}

// NewMockRepository creates a new mock repository for testing
func NewMockRepository() *MockRepository {
	return &MockRepository{
		records:         make(map[string]*ProcessingRecord),
		attempts:        make(map[string][]ProcessingAttempt),
		orderTxns:       make(map[string][]OrderTransaction),
		syncRuns:        make(map[int64]*mockSyncRun),
		apiCalls:        make([]APICall, 0),
		ProviderFetches: make([]ProviderFetchLog, 0),
		ledgers:         make(map[string][]*OrderLedger),
		ledgerCharges:   make(map[int64][]LedgerCharge),
		categoryCache:   make(map[string]CategoryCacheEntry),
		snapshots:       make(map[string][]TransactionSnapshot),
		unmatchedOrders: make(map[string]UnmatchedOrder),
		nextRunID:       1,
		nextLedgerID:    1,
		nextChargeID:    1,
	}
}

// Compile-time check that MockRepository implements Repository
var _ Repository = (*MockRepository)(nil)

// Close does nothing for mock
func (m *MockRepository) Close() error {
	return nil
}

// SaveRecord saves a record to the in-memory map
func (m *MockRepository) SaveRecord(record *ProcessingRecord) error {
	m.SaveRecordCalled = true
	m.LastSavedRecord = record
	if m.SaveRecordErr != nil {
		return m.SaveRecordErr
	}
	m.applySaveRecord(record)
	return nil
}

// SaveRecordWithTransactions atomically saves a record and replaces the
// order's current order_transactions associations.
func (m *MockRepository) SaveRecordWithTransactions(record *ProcessingRecord, txns []OrderTransaction) error {
	m.SaveRecordCalled = true
	m.LastSavedRecord = record
	if m.SaveRecordErr != nil {
		return m.SaveRecordErr
	}
	if m.ReplaceOrderTransactionsErr != nil {
		return m.ReplaceOrderTransactionsErr
	}
	m.applySaveRecord(record)
	m.applyReplaceOrderTransactions(record.OrderID, txns)
	return nil
}

func (m *MockRepository) applySaveRecord(record *ProcessingRecord) {
	// Deep copy to avoid test mutations
	copied := *record
	m.attempts[record.OrderID] = append(m.attempts[record.OrderID], ProcessingAttempt{ProcessingRecord: copied})
	existing, ok := m.records[record.OrderID]
	if ok && finishesOrder(existing) && !replacesSuccess(record) {
		return
	}
	if ok {
		copied.MultiDeliveryData = keptMultiDeliveryData(record, existing.MultiDeliveryData)
	}
	m.records[record.OrderID] = &copied
}

// ClearUnfinishedMerge forgets the unfinished merge into mergedID that the
// order's record keeps.
func (m *MockRepository) ClearUnfinishedMerge(orderID, mergedID string) error {
	record, ok := m.records[orderID]
	if !ok {
		return nil
	}
	info, err := record.GetMultiDeliveryInfo()
	if err != nil || info == nil || !info.UnfinishedMerge || info.ConsolidatedTransactionID != mergedID {
		return nil
	}
	info.UnfinishedMerge = false
	cleared := *record
	if err := cleared.SetMultiDeliveryInfo(info); err != nil {
		return err
	}
	m.records[orderID] = &cleared
	return nil
}

// UnfinishedMergeOrderIDs returns the orders whose record keeps an unfinished merge.
func (m *MockRepository) UnfinishedMergeOrderIDs() ([]string, error) {
	var ids []string
	for id, record := range m.records {
		if record.KeepsUnfinishedMerge() {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// GetAttemptsByOrderID retrieves append-only attempts for an order.
func (m *MockRepository) GetAttemptsByOrderID(orderID string) ([]ProcessingAttempt, error) {
	attempts := m.attempts[orderID]
	result := make([]ProcessingAttempt, len(attempts))
	copy(result, attempts)
	return result, nil
}

// supersede marks the order's current associations that match as out of date.
func (m *MockRepository) supersede(orderID string, match func(OrderTransaction) bool) {
	for i, txn := range m.orderTxns[orderID] {
		if txn.SupersededAt == "" && match(txn) {
			m.orderTxns[orderID][i].SupersededAt = time.Now().UTC().Format(time.RFC3339)
		}
	}
}

// ReplaceOrderTransactions records what an order owns after it was matched (again).
func (m *MockRepository) ReplaceOrderTransactions(orderID string, txns []OrderTransaction) error {
	if m.ReplaceOrderTransactionsErr != nil {
		return m.ReplaceOrderTransactionsErr
	}
	m.applyReplaceOrderTransactions(orderID, txns)
	return nil
}

func (m *MockRepository) applyReplaceOrderTransactions(orderID string, txns []OrderTransaction) {
	keepRefunds := !hasRefund(txns)
	replaced := make(map[string]bool, len(txns))
	for _, id := range orderTransactionIDs(txns) {
		replaced[id] = true
	}
	m.supersede(orderID, func(txn OrderTransaction) bool {
		return !keepRefunds || txn.Role != OrderTransactionRoleRefund || replaced[txn.TransactionID]
	})
	for _, txn := range txns {
		txn.OrderID = orderID
		m.orderTxns[orderID] = append(m.orderTxns[orderID], txn)
	}
}

// RetargetOrderTransaction records txn in place of oldTxnID.
func (m *MockRepository) RetargetOrderTransaction(oldTxnID string, txn *OrderTransaction) error {
	if txn == nil {
		return nil
	}
	m.supersede(txn.OrderID, func(old OrderTransaction) bool {
		return old.TransactionID == oldTxnID || old.TransactionID == txn.TransactionID
	})
	copied := *txn
	m.orderTxns[txn.OrderID] = append(m.orderTxns[txn.OrderID], copied)
	return nil
}

// GetOrderTransactions retrieves Monarch transaction associations for an order.
func (m *MockRepository) GetOrderTransactions(orderID string) ([]OrderTransaction, error) {
	txns := m.orderTxns[orderID]
	result := make([]OrderTransaction, len(txns))
	copy(result, txns)
	return result, nil
}

// GetRecord retrieves a record from the in-memory map
func (m *MockRepository) GetRecord(orderID string) (*ProcessingRecord, error) {
	m.GetRecordCalled = true
	if m.GetRecordErr != nil {
		return nil, m.GetRecordErr
	}
	record, ok := m.records[orderID]
	if !ok {
		return nil, nil
	}
	return record, nil
}

// IsProcessed checks if an order exists with success status and not dry-run
func (m *MockRepository) IsProcessed(orderID string) (bool, error) {
	m.IsProcessedCalled = true
	if m.IsProcessedErr != nil {
		return false, m.IsProcessedErr
	}
	record, ok := m.records[orderID]
	if !ok {
		return false, nil
	}
	return record.Status == "success" && !record.DryRun, nil
}

// TransactionClaims returns every transaction that a synced order currently owns,
// plus active refund rows on pending or failed mixed orders.
func (m *MockRepository) TransactionClaims() ([]TransactionClaim, error) {
	var claims []TransactionClaim
	for orderID, record := range m.records {
		refundOnly := record.Status == "pending" || record.Status == "failed"
		if record.DryRun || (record.Status != "success" && record.Status != "provisional" && !refundOnly) {
			continue
		}
		claim := TransactionClaim{OrderID: orderID, Provider: record.Provider, Status: record.Status}
		seen := map[string]bool{"": true}
		add := func(txnID, role string) {
			if !seen[txnID] {
				seen[txnID] = true
				claim.TransactionID, claim.Role = txnID, role
				claims = append(claims, claim)
			}
		}
		if !refundOnly {
			add(record.TransactionID, "")
		}
		for _, txn := range m.orderTxns[orderID] {
			if refundOnly && txn.Role != OrderTransactionRoleRefund {
				continue
			}
			leftover := record.TransactionID != "" && (txn.Role == "matched" || txn.Role == "posted_replacement")
			if run, ok := m.syncRuns[txn.RunID]; txn.SupersededAt == "" && !leftover && (!ok || !run.dryRun) {
				add(txn.TransactionID, txn.Role)
			}
		}
	}
	sort.Slice(claims, func(i, j int) bool {
		a, b := claims[i], claims[j]
		if a.OrderID != b.OrderID {
			return a.OrderID < b.OrderID
		}
		if a.Role != b.Role {
			return a.Role < b.Role
		}
		return a.TransactionID < b.TransactionID
	})
	return claims, nil
}

// GetStats returns mock statistics. daysBack <= 0 returns all-time statistics;
// daysBack > 0 restricts to records processed within the last N days.
func (m *MockRepository) GetStats(daysBack int) (*Stats, error) {
	if m.GetStatsErr != nil {
		return nil, m.GetStatsErr
	}

	acc := newStatsAccumulator(daysBack, time.Now())
	for _, record := range m.records {
		acc.add(
			record.Provider,
			record.Status,
			record.DryRun,
			record.OrderTotal,
			record.SplitCount,
			sql.NullTime{Time: record.ProcessedAt, Valid: !record.ProcessedAt.IsZero()},
		)
	}

	return acc.finish(), nil
}

// StartSyncRun creates a new sync run and returns its ID
func (m *MockRepository) StartSyncRun(provider string, lookbackDays int, dryRun bool) (int64, error) {
	m.StartSyncRunCalled = true
	if m.StartSyncRunErr != nil {
		return 0, m.StartSyncRunErr
	}

	id := m.nextRunID
	m.nextRunID++

	m.syncRuns[id] = &mockSyncRun{
		id:           id,
		provider:     provider,
		startedAt:    time.Now().UTC().Format(time.RFC3339),
		lookbackDays: lookbackDays,
		dryRun:       dryRun,
	}

	return id, nil
}

// CompleteSyncRun marks a sync run as complete
func (m *MockRepository) CompleteSyncRun(runID int64, ordersFound, processed, skipped, errors int) error {
	if m.CompleteSyncRunErr != nil {
		return m.CompleteSyncRunErr
	}

	run, ok := m.syncRuns[runID]
	if !ok {
		return nil
	}

	run.ordersFound = ordersFound
	run.processed = processed
	run.skipped = skipped
	run.errors = errors
	run.completed = true
	run.completedAt = time.Now().UTC().Format(time.RFC3339)

	return nil
}

// LogAPICall logs an API call
func (m *MockRepository) LogAPICall(call *APICall) error {
	m.LogAPICallCalled = true
	if m.LogAPICallErr != nil {
		return m.LogAPICallErr
	}
	m.apiCalls = append(m.apiCalls, *call)
	return nil
}

// GetAPICallsByOrderID retrieves API calls for an order
func (m *MockRepository) GetAPICallsByOrderID(orderID string) ([]APICall, error) {
	var result []APICall
	for _, call := range m.apiCalls {
		if call.OrderID == orderID {
			result = append(result, call)
		}
	}
	return result, nil
}

// LogProviderFetch logs a provider fetch snapshot.
func (m *MockRepository) LogProviderFetch(fetch *ProviderFetchLog) error {
	if fetch == nil {
		return nil
	}
	m.ProviderFetches = append(m.ProviderFetches, *fetch)
	return nil
}

// ListOrders returns orders matching the given filters with pagination
func (m *MockRepository) ListOrders(filters OrderFilters) (*OrderListResult, error) {
	// Collect candidate records (from latest matching processing_attempts per
	// order_id when RunID > 0, or processing_records otherwise).
	var candidates []*ProcessingRecord
	if filters.RunID > 0 {
		for _, attempts := range m.attempts {
			var latest *ProcessingRecord
			for i := range attempts {
				if attempts[i].RunID == filters.RunID {
					cp := attempts[i].ProcessingRecord
					latest = &cp
				}
			}
			if latest != nil {
				candidates = append(candidates, latest)
			}
		}
	} else {
		for _, r := range m.records {
			candidates = append(candidates, r)
		}
	}

	var matching []*ProcessingRecord
	var cutoff time.Time
	if filters.DaysBack > 0 {
		cutoff = time.Now().AddDate(0, 0, -filters.DaysBack)
	}
	for _, r := range candidates {
		// Apply provider filter (case-insensitive)
		if filters.Provider != "" && !strings.EqualFold(r.Provider, filters.Provider) {
			continue
		}
		// Apply status filter (case-insensitive)
		if filters.Status != "" && !strings.EqualFold(r.Status, filters.Status) {
			continue
		}
		// Apply days-back filter
		if filters.DaysBack > 0 && !r.OrderDate.After(cutoff) {
			continue
		}
		// Apply search filter (case-insensitive substring on OrderID)
		if filters.Search != "" && !containsIgnoreCase(r.OrderID, filters.Search) {
			continue
		}
		// Apply needs-review filter
		if filters.NeedsReview != nil && RecordNeedsReview(r, filters.ReviewThreshold) != *filters.NeedsReview {
			continue
		}
		matching = append(matching, r)
	}

	// Deterministic sort matching SQLite's OrderBy / OrderDesc semantics
	sort.SliceStable(matching, func(i, j int) bool {
		a, b := matching[i], matching[j]
		var less bool
		switch filters.OrderBy {
		case "date":
			if !a.OrderDate.Equal(b.OrderDate) {
				less = a.OrderDate.Before(b.OrderDate)
			} else {
				less = a.OrderID < b.OrderID
			}
		case "total":
			if a.OrderTotal != b.OrderTotal {
				less = a.OrderTotal < b.OrderTotal
			} else {
				less = a.OrderID < b.OrderID
			}
		default: // "processed_at"
			if !a.ProcessedAt.Equal(b.ProcessedAt) {
				less = a.ProcessedAt.Before(b.ProcessedAt)
			} else {
				less = a.OrderID < b.OrderID
			}
		}
		if filters.OrderDesc {
			return !less
		}
		return less
	})

	// Apply defaults
	limit := filters.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	if filters.Offset < 0 {
		filters.Offset = 0
	}

	// Apply pagination
	total := len(matching)
	start := filters.Offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}

	return &OrderListResult{
		Orders:     matching[start:end],
		TotalCount: total,
		Limit:      limit,
		Offset:     filters.Offset,
	}, nil
}

// SearchItems searches for items across all orders
func (m *MockRepository) SearchItems(query string, limit int) ([]ItemSearchResult, error) {
	if strings.TrimSpace(query) == "" {
		return []ItemSearchResult{}, nil
	}
	if limit == 0 {
		limit = 50
	}

	var results []ItemSearchResult
	for _, r := range m.records {
		for _, item := range r.Items {
			// Simple case-insensitive contains match on item name or SKU
			if containsIgnoreCase(item.Name, query) || containsIgnoreCase(item.SKU, query) {
				results = append(results, ItemSearchResult{
					OrderID:   r.OrderID,
					Provider:  r.Provider,
					OrderDate: r.OrderDate.Format("2006-01-02"),
					ItemName:  item.Name,
					ItemPrice: item.TotalPrice,
					SKU:       item.SKU,
					Category:  item.Category,
				})
				if len(results) >= limit {
					return results, nil
				}
			}
		}
	}
	return results, nil
}

// containsIgnoreCase is a helper for case-insensitive string matching
func containsIgnoreCase(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr ||
		len(substr) == 0 ||
		(len(s) > 0 && containsIgnoreCaseImpl(s, substr)))
}

func containsIgnoreCaseImpl(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if equalFoldAt(s, i, substr) {
			return true
		}
	}
	return false
}

func equalFoldAt(s string, start int, substr string) bool {
	for j := 0; j < len(substr); j++ {
		c1 := s[start+j]
		c2 := substr[j]
		if c1 != c2 {
			// Simple ASCII case folding
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c2 >= 'A' && c2 <= 'Z' {
				c2 += 'a' - 'A'
			}
			if c1 != c2 {
				return false
			}
		}
	}
	return true
}

func toMockSyncRun(r *mockSyncRun) SyncRun {
	status := "running"
	if r.completed {
		status = "completed"
	}
	return SyncRun{
		ID:              r.id,
		Provider:        r.provider,
		StartedAt:       r.startedAt,
		CompletedAt:     r.completedAt,
		LookbackDays:    r.lookbackDays,
		DryRun:          r.dryRun,
		OrdersFound:     r.ordersFound,
		OrdersProcessed: r.processed,
		OrdersSkipped:   r.skipped,
		OrdersErrored:   r.errors,
		Status:          status,
	}
}

// ListSyncRuns returns sync runs matching filters with deterministic pagination.
func (m *MockRepository) ListSyncRuns(filters SyncRunFilters) (*SyncRunListResult, error) {
	if filters.Limit <= 0 {
		filters.Limit = 20
	}
	if filters.Limit > 100 {
		filters.Limit = 100
	}
	if filters.Offset < 0 {
		filters.Offset = 0
	}

	providerKey := config.NormalizeProviderKey(filters.Provider)
	matching := make([]SyncRun, 0, len(m.syncRuns))
	for _, r := range m.syncRuns {
		if providerKey != "" && config.NormalizeProviderKey(r.provider) != providerKey {
			continue
		}
		if filters.DryRun != nil && r.dryRun != *filters.DryRun {
			continue
		}
		matching = append(matching, toMockSyncRun(r))
	}

	sort.SliceStable(matching, func(i, j int) bool {
		if matching[i].StartedAt != matching[j].StartedAt {
			return matching[i].StartedAt > matching[j].StartedAt
		}
		return matching[i].ID > matching[j].ID
	})

	totalCount := len(matching)
	if filters.Offset >= totalCount {
		return &SyncRunListResult{
			Runs:       []SyncRun{},
			TotalCount: totalCount,
			Limit:      filters.Limit,
			Offset:     filters.Offset,
		}, nil
	}

	end := filters.Offset + filters.Limit
	if end > totalCount {
		end = totalCount
	}

	return &SyncRunListResult{
		Runs:       matching[filters.Offset:end],
		TotalCount: totalCount,
		Limit:      filters.Limit,
		Offset:     filters.Offset,
	}, nil
}

// GetSyncRun retrieves a sync run by ID (implements SyncRunRepository interface)
func (m *MockRepository) GetSyncRun(runID int64) (*SyncRun, error) {
	r, ok := m.syncRuns[runID]
	if !ok {
		return nil, nil
	}
	run := toMockSyncRun(r)
	return &run, nil
}

// Helper methods for test setup

// AddRecord adds a record directly (for test setup)
func (m *MockRepository) AddRecord(record *ProcessingRecord) {
	if record != nil {
		m.records[record.OrderID] = record
		m.attempts[record.OrderID] = append(m.attempts[record.OrderID], ProcessingAttempt{ProcessingRecord: *record})
	}
}

// GetAllRecords returns all stored records (for assertions)
func (m *MockRepository) GetAllRecords() []*ProcessingRecord {
	result := make([]*ProcessingRecord, 0, len(m.records))
	for _, r := range m.records {
		result = append(result, r)
	}
	return result
}

// GetMockSyncRun returns the internal mockSyncRun for test assertions
func (m *MockRepository) GetMockSyncRun(id int64) *mockSyncRun {
	return m.syncRuns[id]
}

// Reset clears all data and flags (for reuse between tests)
func (m *MockRepository) Reset() {
	m.records = make(map[string]*ProcessingRecord)
	m.attempts = make(map[string][]ProcessingAttempt)
	m.orderTxns = make(map[string][]OrderTransaction)
	m.syncRuns = make(map[int64]*mockSyncRun)
	m.apiCalls = make([]APICall, 0)
	m.ProviderFetches = make([]ProviderFetchLog, 0)
	m.ledgers = make(map[string][]*OrderLedger)
	m.ledgerCharges = make(map[int64][]LedgerCharge)
	m.categoryCache = make(map[string]CategoryCacheEntry)
	m.snapshots = make(map[string][]TransactionSnapshot)
	m.nextRunID = 1
	m.nextLedgerID = 1
	m.nextChargeID = 1
	m.SaveRecordCalled = false
	m.LastSavedRecord = nil
	m.GetRecordCalled = false
	m.IsProcessedCalled = false
	m.StartSyncRunCalled = false
	m.LogAPICallCalled = false
	m.SaveLedgerCalled = false
	m.LastSavedLedger = nil
	m.SaveRecordErr = nil
	m.ReplaceOrderTransactionsErr = nil
	m.GetRecordErr = nil
	m.IsProcessedErr = nil
	m.StartSyncRunErr = nil
	m.CompleteSyncRunErr = nil
	m.LogAPICallErr = nil
	m.SaveLedgerErr = nil
}

// ================================================================
// LEDGER REPOSITORY METHODS
// ================================================================

// SaveLedger saves a ledger snapshot with its charges
func (m *MockRepository) SaveLedger(ledger *OrderLedger) error {
	m.SaveLedgerCalled = true
	m.LastSavedLedger = ledger
	if m.SaveLedgerErr != nil {
		return m.SaveLedgerErr
	}

	// Assign ID
	ledger.ID = m.nextLedgerID
	m.nextLedgerID++

	// Calculate version based on existing ledgers for this order
	existingLedgers := m.ledgers[ledger.OrderID]
	ledger.LedgerVersion = len(existingLedgers) + 1

	// Deep copy the ledger
	copied := *ledger

	// Process and store charges
	var charges []LedgerCharge
	for i := range ledger.Charges {
		charge := ledger.Charges[i]
		charge.ID = m.nextChargeID
		m.nextChargeID++
		charge.OrderLedgerID = copied.ID
		charge.OrderID = copied.OrderID
		charge.SyncRunID = copied.SyncRunID
		charges = append(charges, charge)
	}
	copied.Charges = charges

	// Store in ledgers map (append to history)
	m.ledgers[ledger.OrderID] = append(m.ledgers[ledger.OrderID], &copied)

	// Store charges by ledger ID
	m.ledgerCharges[copied.ID] = charges

	return nil
}

// GetLatestLedger retrieves the most recent ledger for an order
func (m *MockRepository) GetLatestLedger(orderID string) (*OrderLedger, error) {
	ledgers := m.ledgers[orderID]
	if len(ledgers) == 0 {
		return nil, nil
	}
	// Return the last one (most recent)
	latest := ledgers[len(ledgers)-1]
	// Attach charges
	result := *latest
	result.Charges = m.ledgerCharges[latest.ID]
	return &result, nil
}

// GetLedgerHistory retrieves all ledger snapshots for an order (newest first)
func (m *MockRepository) GetLedgerHistory(orderID string) ([]*OrderLedger, error) {
	ledgers := m.ledgers[orderID]
	if len(ledgers) == 0 {
		return nil, nil
	}

	// Return in reverse order (newest first)
	result := make([]*OrderLedger, len(ledgers))
	for i, l := range ledgers {
		copied := *l
		copied.Charges = m.ledgerCharges[l.ID]
		result[len(ledgers)-1-i] = &copied
	}
	return result, nil
}

// GetLedgerByID retrieves a specific ledger by ID
func (m *MockRepository) GetLedgerByID(id int64) (*OrderLedger, error) {
	for _, ledgers := range m.ledgers {
		for _, l := range ledgers {
			if l.ID == id {
				result := *l
				result.Charges = m.ledgerCharges[l.ID]
				return &result, nil
			}
		}
	}
	return nil, nil
}

// ListLedgers returns ledgers matching the given filters with pagination
func (m *MockRepository) ListLedgers(filters LedgerFilters) (*LedgerListResult, error) {
	var matching []*OrderLedger

	for _, ledgers := range m.ledgers {
		for _, l := range ledgers {
			// Apply filters
			if filters.OrderID != "" && l.OrderID != filters.OrderID {
				continue
			}
			if filters.Provider != "" && !strings.EqualFold(l.Provider, filters.Provider) {
				continue
			}
			if filters.State != "" && l.LedgerState != filters.State {
				continue
			}
			matching = append(matching, l)
		}
	}

	// Apply defaults
	limit := filters.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	if filters.Offset < 0 {
		filters.Offset = 0
	}

	// Apply pagination
	total := len(matching)
	start := filters.Offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}

	return &LedgerListResult{
		Ledgers:    matching[start:end],
		TotalCount: total,
		Limit:      limit,
		Offset:     filters.Offset,
	}, nil
}

// GetCachedCategory returns the cached entry for cacheKey (nil, nil if absent).
func (m *MockRepository) GetCachedCategory(cacheKey string) (*CategoryCacheEntry, error) {
	key := strings.ToLower(strings.TrimSpace(cacheKey))
	if key == "" {
		return nil, nil
	}
	entry, ok := m.categoryCache[key]
	if !ok {
		return nil, nil
	}
	entry.HitCount++
	entry.LastUsedAt = time.Now().UTC()
	m.categoryCache[key] = entry
	copied := entry
	if entry.Confidence != nil {
		v := *entry.Confidence
		copied.Confidence = &v
	}
	return &copied, nil
}

// UpsertCachedCategory inserts or updates a cached item-to-category mapping.
func (m *MockRepository) UpsertCachedCategory(entry *CategoryCacheEntry) error {
	if entry == nil {
		return fmt.Errorf("cache entry cannot be nil")
	}
	key := strings.ToLower(strings.TrimSpace(entry.CacheKey))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(entry.ItemName))
	}
	if key == "" {
		return fmt.Errorf("cache_key is required")
	}
	if strings.TrimSpace(entry.CategoryID) == "" {
		return fmt.Errorf("category_id is required")
	}
	now := time.Now().UTC()
	copied := *entry
	copied.CacheKey = key
	if strings.TrimSpace(copied.ItemName) == "" {
		copied.ItemName = key
	}
	if strings.TrimSpace(copied.Source) == "" {
		copied.Source = "llm"
	}
	if copied.Confidence != nil {
		v := *copied.Confidence
		copied.Confidence = &v
	} else if strings.EqualFold(copied.Source, CacheSourceUser) || strings.EqualFold(copied.Source, CacheSourceLearned) {
		v := 1.0
		copied.Confidence = &v
	}
	if existing, ok := m.categoryCache[key]; ok {
		copied.CreatedAt = existing.CreatedAt
		copied.HitCount = existing.HitCount
	} else {
		copied.CreatedAt = now
	}
	copied.UpdatedAt = now
	copied.LastUsedAt = now
	m.categoryCache[key] = copied
	return nil
}

// ListCachedCategories returns cached entries matching an optional filter.
func (m *MockRepository) ListCachedCategories(filter string, limit int) ([]CategoryCacheEntry, error) {
	return m.ListCachedCategoriesFiltered(CategoryCacheFilter{
		Query: filter,
		Limit: limit,
	})
}

// ListCachedCategoriesFiltered returns cached entries matching query, source,
// and needs_review filters.
func (m *MockRepository) ListCachedCategoriesFiltered(filter CategoryCacheFilter) ([]CategoryCacheEntry, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	trimmed := strings.ToLower(strings.TrimSpace(filter.Query))
	trimmedSource := strings.ToLower(strings.TrimSpace(filter.Source))
	entries := make([]CategoryCacheEntry, 0, len(m.categoryCache))
	for _, entry := range m.categoryCache {
		if trimmed != "" &&
			!strings.Contains(strings.ToLower(entry.ItemName), trimmed) &&
			!strings.Contains(strings.ToLower(entry.CacheKey), trimmed) &&
			!strings.Contains(strings.ToLower(entry.CategoryName), trimmed) {
			continue
		}
		normSource := strings.ToLower(strings.TrimSpace(entry.Source))
		if normSource == "" {
			normSource = CacheSourceLLM
		}
		if trimmedSource != "" && normSource != trimmedSource {
			continue
		}
		if filter.NeedsReview != nil && CacheEntryNeedsReview(entry, filter.ReviewThreshold) != *filter.NeedsReview {
			continue
		}
		entries = append(entries, cloneCategoryCacheEntry(entry))
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].LastUsedAt.Equal(entries[j].LastUsedAt) {
			return entries[i].LastUsedAt.After(entries[j].LastUsedAt)
		}
		return entries[i].CacheKey < entries[j].CacheKey
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

// ListAllCachedCategories returns every cached entry without a row cap, ordered
// by LastUsedAt DESC, CacheKey ASC.
func (m *MockRepository) ListAllCachedCategories() ([]CategoryCacheEntry, error) {
	entries := make([]CategoryCacheEntry, 0, len(m.categoryCache))
	for _, entry := range m.categoryCache {
		entries = append(entries, cloneCategoryCacheEntry(entry))
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].LastUsedAt.Equal(entries[j].LastUsedAt) {
			return entries[i].LastUsedAt.After(entries[j].LastUsedAt)
		}
		return entries[i].CacheKey < entries[j].CacheKey
	})
	return entries, nil
}

func cloneCategoryCacheEntry(entry CategoryCacheEntry) CategoryCacheEntry {
	copied := entry
	if entry.Confidence != nil {
		v := *entry.Confidence
		copied.Confidence = &v
	}
	return copied
}

// ListCachedCategoriesBySources returns cached entries whose source matches
// any entry in sources, ordered by source priority (user > learned > llm),
// HitCount DESC, LastUsedAt DESC, CacheKey ASC.
func (m *MockRepository) ListCachedCategoriesBySources(sources []string, limit int) ([]CategoryCacheEntry, error) {
	allowed := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		if clean := strings.ToLower(strings.TrimSpace(src)); clean != "" {
			allowed[clean] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return []CategoryCacheEntry{}, nil
	}

	entries := make([]CategoryCacheEntry, 0, len(m.categoryCache))
	for _, entry := range m.categoryCache {
		src := strings.ToLower(strings.TrimSpace(entry.Source))
		if _, ok := allowed[src]; !ok {
			continue
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		ri := SourceRank(strings.ToLower(entries[i].Source))
		rj := SourceRank(strings.ToLower(entries[j].Source))
		if ri != rj {
			return ri > rj
		}
		if entries[i].HitCount != entries[j].HitCount {
			return entries[i].HitCount > entries[j].HitCount
		}
		if !entries[i].LastUsedAt.Equal(entries[j].LastUsedAt) {
			return entries[i].LastUsedAt.After(entries[j].LastUsedAt)
		}
		return entries[i].CacheKey < entries[j].CacheKey
	})
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

// DeleteCachedCategory removes the entry matching cacheKey exactly.
func (m *MockRepository) DeleteCachedCategory(cacheKey string) (bool, error) {
	key := strings.ToLower(strings.TrimSpace(cacheKey))
	if key == "" {
		return false, nil
	}
	if _, ok := m.categoryCache[key]; !ok {
		return false, nil
	}
	delete(m.categoryCache, key)
	return true, nil
}

// DeleteCachedCategories removes entries whose cache_key or item_name contains pattern.
func (m *MockRepository) DeleteCachedCategories(pattern string) (int64, error) {
	trimmed := strings.ToLower(strings.TrimSpace(pattern))
	if trimmed == "" {
		return 0, fmt.Errorf("delete pattern cannot be empty")
	}
	var removed int64
	for key, entry := range m.categoryCache {
		if strings.Contains(strings.ToLower(key), trimmed) ||
			strings.Contains(strings.ToLower(entry.ItemName), trimmed) {
			delete(m.categoryCache, key)
			removed++
		}
	}
	return removed, nil
}

// ClearCategoryCache removes all entries from the mock cache.
func (m *MockRepository) ClearCategoryCache() (int64, error) {
	removed := int64(len(m.categoryCache))
	m.categoryCache = make(map[string]CategoryCacheEntry)
	return removed, nil
}

// UpsertCachedCategoryPreserving mirrors Storage: it never overwrites an entry
// whose source outranks the new entry's source.
func (m *MockRepository) UpsertCachedCategoryPreserving(entry *CategoryCacheEntry) (bool, error) {
	if entry == nil {
		return false, fmt.Errorf("cache entry cannot be nil")
	}
	key := strings.ToLower(strings.TrimSpace(entry.CacheKey))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(entry.ItemName))
	}
	if key == "" {
		return false, fmt.Errorf("cache_key is required")
	}
	if strings.TrimSpace(entry.CategoryID) == "" {
		return false, fmt.Errorf("category_id is required")
	}
	if existing, ok := m.categoryCache[key]; ok && SourceRank(existing.Source) > SourceRank(entry.Source) {
		return false, nil
	}
	if err := m.UpsertCachedCategory(entry); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteCachedCategoryIfSource removes the entry when its source matches.
func (m *MockRepository) DeleteCachedCategoryIfSource(cacheKey, source string) (bool, error) {
	key := strings.ToLower(strings.TrimSpace(cacheKey))
	if existing, ok := m.categoryCache[key]; ok && existing.Source == source {
		delete(m.categoryCache, key)
		return true, nil
	}
	return false, nil
}

// PeekCachedCategory returns the entry without touching hit counters.
func (m *MockRepository) PeekCachedCategory(cacheKey string) (*CategoryCacheEntry, error) {
	entry, ok := m.categoryCache[strings.ToLower(strings.TrimSpace(cacheKey))]
	if !ok {
		return nil, nil
	}
	copied := entry
	if entry.Confidence != nil {
		v := *entry.Confidence
		copied.Confidence = &v
	}
	return &copied, nil
}

// ListRecentRecords returns successful, non-dry-run records processed since
// the given time, optionally filtered by provider (case-insensitive).
func (m *MockRepository) ListRecentRecords(since time.Time, provider string) ([]ProcessingRecord, error) {
	out := []ProcessingRecord{}
	for _, r := range m.records {
		if r.Status != "success" || r.DryRun || r.ProcessedAt.Before(since) {
			continue
		}
		if provider != "" && !strings.EqualFold(r.Provider, provider) {
			continue
		}
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProcessedAt.After(out[j].ProcessedAt) })
	return out, nil
}

// SaveTransactionSnapshot stores a pre-mutation Monarch transaction snapshot in memory.
func (m *MockRepository) SaveTransactionSnapshot(snapshot *TransactionSnapshot) error {
	if snapshot == nil {
		return nil
	}
	if strings.TrimSpace(snapshot.OrderID) == "" {
		return fmt.Errorf("snapshot order_id is required")
	}
	if strings.TrimSpace(snapshot.TransactionID) == "" {
		return fmt.Errorf("snapshot transaction_id is required")
	}

	if m.snapshots == nil {
		m.snapshots = make(map[string][]TransactionSnapshot)
	}

	copied := *snapshot
	if strings.TrimSpace(copied.Role) == "" {
		copied.Role = SnapshotRoleMatched
	}
	if copied.CapturedAt.IsZero() {
		copied.CapturedAt = time.Now()
	}
	if len(snapshot.OriginalTagIDs) > 0 {
		copied.OriginalTagIDs = append([]string(nil), snapshot.OriginalTagIDs...)
	} else {
		copied.OriginalTagIDs = []string{}
	}

	list := m.snapshots[snapshot.OrderID]
	for i := range list {
		if list[i].TransactionID == snapshot.TransactionID && list[i].RevertedAt == nil {
			preserve := snapshot.RunID != 0 && list[i].RunID == snapshot.RunID
			if !preserve {
				if rec, ok := m.records[snapshot.OrderID]; ok && !rec.DryRun && (rec.Status == "success" || rec.Status == "provisional") {
					preserve = true
				}
				for _, call := range m.apiCalls {
					if call.OrderID == snapshot.OrderID && call.TransactionID == snapshot.TransactionID &&
						call.RunID == list[i].RunID && !call.DryRun && call.Phase == "intent" &&
						(call.Method == "Transactions.Update" || call.Method == "Transactions.UpdateSplits") {
						preserve = true
					}
				}
			}
			if preserve {
				if snapshot.WasSplit {
					list[i].WasSplit = true
				}
				if snapshot.OwnerModified {
					list[i].OwnerModified = true
				}
				if snapshot.WasConsolidated {
					list[i].Role, list[i].WasConsolidated = copied.Role, true
				}
			} else {
				copied.ID = list[i].ID
				list[i] = copied
			}
			m.snapshots[snapshot.OrderID] = list
			return nil
		}
	}

	copied.ID = int64(len(list) + 1)
	m.snapshots[snapshot.OrderID] = append(list, copied)
	return nil
}

// GetTransactionSnapshots returns active (non-reverted) snapshots for orderID in capture order.
func (m *MockRepository) GetTransactionSnapshots(orderID string) ([]TransactionSnapshot, error) {
	list := m.snapshots[orderID]
	var out []TransactionSnapshot
	for _, snap := range list {
		if snap.RevertedAt != nil {
			continue
		}
		cp := snap
		if len(snap.OriginalTagIDs) > 0 {
			cp.OriginalTagIDs = append([]string(nil), snap.OriginalTagIDs...)
		} else {
			cp.OriginalTagIDs = []string{}
		}
		out = append(out, cp)
	}
	return out, nil
}

// RetargetTransactionSnapshot moves or updates an active snapshot when a pending
// transaction posts under a replacement ID (or records owner_modified on the same ID).
func (m *MockRepository) RetargetTransactionSnapshot(orderID, oldTxnID, newTxnID string, ownerModified bool) error {
	orderID = strings.TrimSpace(orderID)
	oldTxnID = strings.TrimSpace(oldTxnID)
	newTxnID = strings.TrimSpace(newTxnID)
	if orderID == "" || oldTxnID == "" || newTxnID == "" {
		return nil
	}

	list := m.snapshots[orderID]
	oldIdx := -1
	for i := range list {
		if list[i].TransactionID == oldTxnID && list[i].RevertedAt == nil {
			oldIdx = i
			break
		}
	}
	if oldIdx < 0 {
		return nil
	}

	if oldTxnID == newTxnID {
		if ownerModified {
			list[oldIdx].OwnerModified = true
			m.snapshots[orderID] = list
		}
		return nil
	}

	now := time.Now()
	mergedOwnerMod := list[oldIdx].OwnerModified || ownerModified
	newIdx := -1
	for i := range list {
		if list[i].TransactionID == newTxnID && list[i].RevertedAt == nil {
			newIdx = i
			break
		}
	}
	if newIdx >= 0 {
		if mergedOwnerMod {
			list[newIdx].OwnerModified = true
		}
		if list[oldIdx].WasSplit {
			list[newIdx].WasSplit = true
		}
		if list[oldIdx].WasConsolidated {
			list[newIdx].WasConsolidated = true
		}
	} else {
		cloned := list[oldIdx]
		cloned.ID = int64(len(list) + 1)
		cloned.TransactionID = newTxnID
		cloned.Role = SnapshotRolePostedReplacement
		cloned.OwnerModified = mergedOwnerMod
		cloned.CapturedAt = now
		cloned.RevertedAt = nil
		if len(list[oldIdx].OriginalTagIDs) > 0 {
			cloned.OriginalTagIDs = append([]string(nil), list[oldIdx].OriginalTagIDs...)
		} else {
			cloned.OriginalTagIDs = []string{}
		}
		list = append(list, cloned)
	}

	t := now
	list[oldIdx].RevertedAt = &t
	m.snapshots[orderID] = list
	return nil
}

// MarkSnapshotsReverted marks all active snapshots for orderID as reverted.
func (m *MockRepository) MarkSnapshotsReverted(orderID string) error {
	now := time.Now()
	list := m.snapshots[orderID]
	for i := range list {
		if list[i].RevertedAt == nil {
			t := now
			list[i].RevertedAt = &t
		}
	}
	m.snapshots[orderID] = list
	return nil
}

// MarkOrderReverted marks an order as reverted in memory.
func (m *MockRepository) MarkOrderReverted(orderID, note string) error {
	return m.MarkOrderRevertedPreservingSnapshots(orderID, note, nil)
}

// MarkOrderRevertedPreservingSnapshots marks an order as reverted in memory
// while leaving active snapshots for keepTxnIDs un-reverted.
func (m *MockRepository) MarkOrderRevertedPreservingSnapshots(orderID, note string, keepTxnIDs []string) error {
	rec, ok := m.records[orderID]
	if !ok {
		return fmt.Errorf("order %q not found", orderID)
	}
	now := time.Now()
	rec.Status = "reverted"
	rec.ErrorMessage = note
	rec.ProcessedAt = now
	copied := *rec
	m.attempts[orderID] = append(m.attempts[orderID], ProcessingAttempt{ProcessingRecord: copied})

	keep := make(map[string]bool, len(keepTxnIDs))
	for _, raw := range keepTxnIDs {
		if id := strings.TrimSpace(raw); id != "" {
			keep[id] = true
		}
	}
	list := m.snapshots[orderID]
	for i := range list {
		if list[i].RevertedAt == nil && !keep[list[i].TransactionID] {
			t := now
			list[i].RevertedAt = &t
		}
	}
	m.snapshots[orderID] = list
	m.supersede(orderID, func(OrderTransaction) bool { return true })
	if m.unmatchedOrders[orderID].State == UnmatchedStateResolved {
		delete(m.unmatchedOrders, orderID)
	}
	return nil
}

// GetLatestProcessedRecord returns the most recent non-dry-run record with status
// 'success' or 'provisional', optionally filtered case-insensitively by provider.
func (m *MockRepository) GetLatestProcessedRecord(provider string) (*ProcessingRecord, error) {
	p := strings.TrimSpace(provider)
	var best *ProcessingRecord
	for _, rec := range m.records {
		if rec.DryRun || (rec.Status != "success" && rec.Status != "provisional") {
			continue
		}
		if p != "" && !strings.EqualFold(rec.Provider, p) {
			continue
		}
		if best == nil || rec.ProcessedAt.After(best.ProcessedAt) {
			best = rec
		}
	}
	if best == nil {
		return nil, nil
	}
	cp := *best
	return &cp, nil
}

func (m *MockRepository) GetUnmatchedOrder(orderID string) (*UnmatchedOrder, error) {
	id := strings.TrimSpace(orderID)
	if id == "" {
		return nil, nil
	}
	existing, ok := m.unmatchedOrders[id]
	if !ok {
		return nil, nil
	}
	cp := copyUnmatchedOrder(existing)
	return &cp, nil
}

func (m *MockRepository) RecordUnmatchedOrder(entry *UnmatchedOrder) error {
	if entry == nil {
		return fmt.Errorf("unmatched order entry cannot be nil")
	}
	id := strings.TrimSpace(entry.OrderID)
	if id == "" {
		return fmt.Errorf("order_id is required")
	}
	provider := strings.ToLower(strings.TrimSpace(entry.Provider))
	if provider == "" {
		return fmt.Errorf("provider is required")
	}
	account := strings.TrimSpace(entry.Account)

	now := time.Now().UTC()
	firstSeen := entry.FirstSeenAt
	if firstSeen.IsZero() {
		firstSeen = now
	} else {
		firstSeen = firstSeen.UTC()
	}
	lastSeen := entry.LastSeenAt
	if lastSeen.IsZero() {
		lastSeen = firstSeen
	} else {
		lastSeen = lastSeen.UTC()
	}
	expected := entry.ExpectedAmount
	if expected == 0 {
		expected = entry.OrderTotal
	}

	existing, exists := m.unmatchedOrders[id]
	if !exists {
		m.unmatchedOrders[id] = UnmatchedOrder{
			OrderID:              id,
			Provider:             provider,
			Account:              account,
			OrderDate:            entry.OrderDate.UTC(),
			OrderTotal:           entry.OrderTotal,
			ExpectedAmount:       expected,
			ItemCount:            entry.ItemCount,
			ItemsSummary:         entry.ItemsSummary,
			Reason:               entry.Reason,
			MatchDiagnosticsJSON: entry.MatchDiagnosticsJSON,
			State:                UnmatchedStateOpen,
			AttemptCount:         1,
			FirstSeenAt:          firstSeen,
			LastSeenAt:           lastSeen,
		}
		return nil
	}

	if existing.State != UnmatchedStateOpen && !entry.ResetDismissed {
		return nil
	}

	if account == "" {
		account = existing.Account
	}
	diag := entry.MatchDiagnosticsJSON
	if diag == "" && !entry.ResetDismissed && entry.Reason == existing.Reason {
		diag = existing.MatchDiagnosticsJSON
	}
	m.unmatchedOrders[id] = UnmatchedOrder{
		OrderID:              id,
		Provider:             provider,
		Account:              account,
		OrderDate:            entry.OrderDate.UTC(),
		OrderTotal:           entry.OrderTotal,
		ExpectedAmount:       expected,
		ItemCount:            entry.ItemCount,
		ItemsSummary:         entry.ItemsSummary,
		Reason:               entry.Reason,
		MatchDiagnosticsJSON: diag,
		State:                UnmatchedStateOpen,
		AttemptCount:         existing.AttemptCount + 1,
		FirstSeenAt:          existing.FirstSeenAt,
		LastSeenAt:           lastSeen,
	}
	return nil
}

func (m *MockRepository) ResolveUnmatchedOrder(orderID, transactionID string, resolvedAt time.Time) error {
	id := strings.TrimSpace(orderID)
	if id == "" {
		return nil
	}
	existing, ok := m.unmatchedOrders[id]
	if !ok || existing.State == UnmatchedStateResolved {
		return nil
	}
	ts := resolvedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}
	existing.State = UnmatchedStateResolved
	existing.ResolvedAt = &ts
	existing.ResolvedTransactionID = strings.TrimSpace(transactionID)
	m.unmatchedOrders[id] = existing
	return nil
}

func (m *MockRepository) DismissUnmatchedOrder(orderID, reason string, dismissedAt time.Time) (bool, error) {
	id := strings.TrimSpace(orderID)
	if id == "" {
		return false, fmt.Errorf("order_id is required")
	}
	existing, ok := m.unmatchedOrders[id]
	if !ok || existing.State != UnmatchedStateOpen {
		return false, nil
	}
	ts := dismissedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}
	existing.State = UnmatchedStateDismissed
	existing.ResolvedAt = &ts
	existing.DismissedReason = strings.TrimSpace(reason)
	m.unmatchedOrders[id] = existing
	return true, nil
}

func (m *MockRepository) DismissUnmatchedOrders(filter UnmatchedFilter, reason string, dismissedAt time.Time) (int64, error) {
	ts := dismissedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}
	var count int64
	filter.State = UnmatchedStateOpen
	filter.Limit = 0
	for id, entry := range m.unmatchedOrders {
		if !matchesUnmatchedFilter(entry, filter) {
			continue
		}
		tCopy := ts
		entry.State = UnmatchedStateDismissed
		entry.ResolvedAt = &tCopy
		entry.DismissedReason = strings.TrimSpace(reason)
		m.unmatchedOrders[id] = entry
		count++
	}
	return count, nil
}

func (m *MockRepository) ListUnmatchedOrders(filter UnmatchedFilter) ([]UnmatchedOrder, error) {
	out := make([]UnmatchedOrder, 0)
	for _, entry := range m.unmatchedOrders {
		if !matchesUnmatchedFilter(entry, filter) {
			continue
		}
		out = append(out, copyUnmatchedOrder(entry))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].OrderDate.Equal(out[j].OrderDate) {
			return out[i].OrderDate.Before(out[j].OrderDate)
		}
		return out[i].OrderID < out[j].OrderID
	})
	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[:filter.Limit]
	}
	return out, nil
}

func matchesUnmatchedFilter(entry UnmatchedOrder, filter UnmatchedFilter) bool {
	state := strings.ToLower(strings.TrimSpace(string(filter.State)))
	if state != "" && state != "all" && string(entry.State) != state {
		return false
	}
	if p := strings.ToLower(strings.TrimSpace(filter.Provider)); p != "" && entry.Provider != p {
		return false
	}
	if filter.HasAccount {
		if entry.Account != strings.TrimSpace(filter.Account) {
			return false
		}
	} else if a := strings.TrimSpace(filter.Account); a != "" && entry.Account != a {
		return false
	}
	if !filter.OlderThan.IsZero() && (entry.OrderDate.IsZero() || !entry.OrderDate.Before(filter.OlderThan.UTC())) {
		return false
	}
	return true
}

func copyUnmatchedOrder(in UnmatchedOrder) UnmatchedOrder {
	cp := in
	if in.ResolvedAt != nil {
		t := *in.ResolvedAt
		cp.ResolvedAt = &t
	}
	return cp
}
