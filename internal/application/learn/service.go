// Package learn implements `itemize learn`: it finds categories the user
// corrected in Monarch after itemize wrote them and feeds those corrections
// back into the categorizer cache (source "learned").
package learn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	domain "github.com/eshaffer321/itemize/internal/domain/learn"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// DefaultConcurrency bounds parallel Monarch lookups.
const DefaultConcurrency = 4

// MonarchAPI is the narrow slice of Monarch the service needs.
type MonarchAPI interface {
	QueryTransactions(ctx context.Context, startDate, endDate time.Time) ([]*monarch.Transaction, error)
	GetTransaction(ctx context.Context, id string) (*monarch.TransactionDetails, error)
	GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error)
	ListCategories(ctx context.Context) ([]*monarch.TransactionCategory, error)
}

// Store is the narrow slice of storage the service needs.
type Store interface {
	ListRecentRecords(since time.Time, provider string) ([]storage.ProcessingRecord, error)
	PeekCachedCategory(cacheKey string) (*storage.CategoryCacheEntry, error)
	UpsertCachedCategoryPreserving(entry *storage.CategoryCacheEntry) (bool, error)
}

// Options controls a learn run.
type Options struct {
	Days             int
	Provider         string
	IncludeMultiItem bool
}

// Plan is the result of scanning: what would be learned and what was skipped.
type Plan struct {
	Proposals      []domain.Proposal
	Skips          []domain.Skip
	RecordsScanned int
}

// ApplyResult reports what Apply wrote.
type ApplyResult struct {
	Written int
	// Preserved counts proposals not written because a higher-ranked entry
	// (e.g. a user override) appeared since planning.
	Preserved int
}

// Service detects and applies learned categories.
type Service struct {
	Monarch     MonarchAPI
	Store       Store
	Rules       []categorizer.Rule
	Excluded    []string
	Logger      *slog.Logger
	Now         func() time.Time
	Concurrency int
}

func (s *Service) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

type recordResult struct {
	props []domain.Proposal
	skips []domain.Skip
}

// Plan scans recent records and returns proposals without writing anything.
func (s *Service) Plan(ctx context.Context, opts Options) (*Plan, error) {
	since := s.now().AddDate(0, 0, -opts.Days)
	records, err := s.Store.ListRecentRecords(since, opts.Provider)
	if err != nil {
		return nil, fmt.Errorf("list recent records: %w", err)
	}
	s.logger().Debug("Scanning processed orders for manual corrections", "records", len(records), "since", since)

	plan := &Plan{RecordsScanned: len(records)}
	if len(records) == 0 {
		return plan, nil
	}

	monarchCats, err := s.Monarch.ListCategories(ctx)
	if err != nil {
		return nil, clients.WrapMonarchError("load Monarch categories", err)
	}
	eligible := clients.EligibleCategories(monarchCats, s.Excluded)
	cats := make([]domain.Category, len(eligible))
	for i, c := range eligible {
		cats[i] = domain.Category{ID: c.ID, Name: c.Name}
	}

	batchByID, err := s.loadBatchTransactions(ctx, records)
	if err != nil {
		return nil, clients.WrapMonarchError("query transactions", err)
	}

	results, err := s.detectAll(ctx, records, batchByID, cats, domain.Options{IncludeMultiItem: opts.IncludeMultiItem})
	if err != nil {
		return nil, err
	}

	var candidates []domain.Proposal
	cachedByKey := make(map[string]*storage.CategoryCacheEntry)
	for _, r := range results {
		plan.Skips = append(plan.Skips, r.skips...)
		for _, p := range r.props {
			skip, entry, err := s.preFilter(p, cachedByKey)
			if err != nil {
				return nil, err
			}
			if skip != nil {
				plan.Skips = append(plan.Skips, *skip)
				continue
			}
			cachedByKey[p.CacheKey] = entry
			candidates = append(candidates, p)
		}
	}

	// Resolve cross-order conflicts BEFORE checking whether the cache already
	// holds the winning category: that way a newer order whose category is
	// already in the cache still outranks an older order in the same window
	// (no flapping), while re-editing any order in Monarch can always update a
	// previous learned entry.
	winners, conflicts := resolveConflicts(candidates)
	plan.Skips = append(plan.Skips, conflicts...)
	for _, p := range winners {
		if entry := cachedByKey[p.CacheKey]; entry != nil && entry.CategoryID == p.NewCategoryID {
			plan.Skips = append(plan.Skips, domain.Skip{
				OrderID: p.OrderID, Provider: p.Provider, ItemName: p.ItemName,
				Reason: domain.SkipAlreadyLearned, Detail: "cache already maps this item to " + p.NewCategoryName,
			})
			continue
		}
		plan.Proposals = append(plan.Proposals, p)
	}
	return plan, nil
}

// loadBatchTransactions fetches Monarch transactions across the date span of
// records in a single windowed query (with a ±7-day posting buffer) to avoid
// N+1 per-record API calls. Any record whose transaction is absent from the
// batch (e.g. posted far outside the window or deleted) falls back to
// GetTransaction in detectOne.
func (s *Service) loadBatchTransactions(ctx context.Context, records []storage.ProcessingRecord) (map[string]*monarch.Transaction, error) {
	minDate, maxDate := s.recordDateWindow(records)
	txns, err := s.Monarch.QueryTransactions(ctx, minDate.AddDate(0, 0, -7), maxDate.AddDate(0, 0, 7))
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*monarch.Transaction, len(txns))
	for _, tx := range txns {
		if tx != nil && tx.ID != "" {
			byID[tx.ID] = tx
		}
	}
	s.logger().Debug("Loaded Monarch transactions in batch window", "count", len(byID))
	return byID, nil
}

func (s *Service) recordDateWindow(records []storage.ProcessingRecord) (time.Time, time.Time) {
	now := s.now()
	minDate, maxDate := now, now
	seeded := false
	consider := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if !seeded {
			minDate, maxDate, seeded = t, t, true
			return
		}
		if t.Before(minDate) {
			minDate = t
		}
		if t.After(maxDate) {
			maxDate = t
		}
	}
	for _, r := range records {
		consider(r.OrderDate)
		consider(r.ProcessedAt)
	}
	if now.After(maxDate) {
		maxDate = now
	}
	return minDate, maxDate
}

// detectAll resolves current Monarch state (from the batch map first, falling
// back to bounded-concurrency lookups for splits or missing IDs) and runs
// domain detection per record. Results keep the order of records.
func (s *Service) detectAll(ctx context.Context, records []storage.ProcessingRecord, batchByID map[string]*monarch.Transaction, cats []domain.Category, dopts domain.Options) ([]recordResult, error) {
	workers := s.Concurrency
	if workers <= 0 {
		workers = DefaultConcurrency
	}
	results := make([]recordResult, len(records))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup

loop:
	for i := range records {
		select {
		case <-ctx.Done():
			break loop
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = s.detectOne(ctx, records[i], batchByID, cats, dopts)
		}(i)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Service) detectOne(ctx context.Context, rec storage.ProcessingRecord, batchByID map[string]*monarch.Transaction, cats []domain.Category, dopts domain.Options) recordResult {
	dr := toDomainRecord(rec)
	failed := func(err error) recordResult {
		s.logger().Warn("Could not load Monarch transaction; skipping order", "order_id", rec.OrderID, "transaction_id", rec.TransactionID, "error", err)
		return recordResult{skips: []domain.Skip{{OrderID: rec.OrderID, Provider: rec.Provider, Reason: domain.SkipFetchFailed, Detail: err.Error()}}}
	}
	if strings.TrimSpace(rec.TransactionID) == "" {
		return recordResult{skips: []domain.Skip{{OrderID: rec.OrderID, Provider: rec.Provider, Reason: domain.SkipTransactionDeleted, Detail: "no transaction recorded"}}}
	}

	rawTx := batchByID[rec.TransactionID]
	if rawTx == nil {
		details, err := s.Monarch.GetTransaction(ctx, rec.TransactionID)
		if err != nil {
			if errors.Is(err, monarch.ErrNotFound) {
				props, skips := domain.Detect(dr, nil, nil, cats, dopts)
				return recordResult{props: props, skips: skips}
			}
			return failed(err)
		}
		if details == nil || details.Transaction == nil {
			props, skips := domain.Detect(dr, nil, nil, cats, dopts)
			return recordResult{props: props, skips: skips}
		}
		rawTx = details.Transaction
	}

	tx := &domain.Transaction{
		ID:        rawTx.ID,
		Amount:    rawTx.Amount,
		Pending:   rawTx.Pending,
		HasSplits: rawTx.HasSplits,
	}
	if rawTx.Category != nil {
		tx.CategoryID, tx.CategoryName = rawTx.Category.ID, rawTx.Category.Name
	}

	var current []domain.CurrentSplit
	if rawTx.HasSplits && !rawTx.Pending {
		splits, err := s.Monarch.GetSplits(ctx, rawTx.ID)
		if err != nil {
			return failed(err)
		}
		for _, sp := range splits {
			if sp == nil {
				continue
			}
			id := sp.CategoryID
			if id == "" && sp.Category != nil {
				id = sp.Category.ID
			}
			current = append(current, domain.CurrentSplit{CategoryID: id, Amount: sp.Amount, Notes: sp.Notes})
		}
	}
	props, skips := domain.Detect(dr, tx, current, cats, dopts)
	return recordResult{props: props, skips: skips}
}

// preFilter applies config-rule and manual-override guards before conflict
// resolution across orders.
func (s *Service) preFilter(p domain.Proposal, seen map[string]*storage.CategoryCacheEntry) (*domain.Skip, *storage.CategoryCacheEntry, error) {
	mk := func(reason domain.SkipReason, detail string) *domain.Skip {
		return &domain.Skip{OrderID: p.OrderID, Provider: p.Provider, ItemName: p.ItemName, Reason: reason, Detail: detail}
	}

	if ruleCat, ok := categorizer.FindRule(s.Rules, categorizer.Item{Name: p.ItemName, Provider: p.Provider}); ok {
		s.logger().Warn("Config rule overrides this item; learning would have no effect", "item", p.ItemName, "rule_category", ruleCat)
		return mk(domain.SkipRuleConflict, "a config rule maps this item to "+ruleCat), nil, nil
	}

	entry, ok := seen[p.CacheKey]
	if !ok {
		var err error
		entry, err = s.Store.PeekCachedCategory(p.CacheKey)
		if err != nil {
			return nil, nil, fmt.Errorf("read cache for %q: %w", p.CacheKey, err)
		}
	}
	if entry != nil && entry.Source == storage.CacheSourceUser {
		if entry.CategoryID == p.NewCategoryID {
			return mk(domain.SkipAlreadyLearned, "cache already maps this item to "+p.NewCategoryName), entry, nil
		}
		return mk(domain.SkipManualOverride, "a manual cache override exists ("+entry.CategoryName+")"), entry, nil
	}
	return nil, entry, nil
}

// resolveConflicts keeps one proposal per cache key: the most recent order's.
// If several orders disagree on the category, the older ones are reported as
// conflicting_evidence; equally recent disagreement drops the key entirely.
func resolveConflicts(in []domain.Proposal) ([]domain.Proposal, []domain.Skip) {
	byKey := map[string][]domain.Proposal{}
	var keys []string
	for _, p := range in {
		if _, ok := byKey[p.CacheKey]; !ok {
			keys = append(keys, p.CacheKey)
		}
		byKey[p.CacheKey] = append(byKey[p.CacheKey], p)
	}
	sort.Strings(keys)

	var out []domain.Proposal
	var skips []domain.Skip
	conflict := func(p domain.Proposal, detail string) {
		skips = append(skips, domain.Skip{OrderID: p.OrderID, Provider: p.Provider, ItemName: p.ItemName, Reason: domain.SkipConflictingEvidence, Detail: detail})
	}
	for _, k := range keys {
		group := byKey[k]
		sort.SliceStable(group, func(i, j int) bool { return group[i].ProcessedAt.After(group[j].ProcessedAt) })
		newest := group[0]

		tie := false
		for _, p := range group[1:] {
			if p.NewCategoryID != newest.NewCategoryID {
				if p.ProcessedAt.Equal(newest.ProcessedAt) {
					tie = true
				}
			}
		}
		if tie {
			for _, p := range group {
				conflict(p, "orders processed at the same time disagree on the category")
			}
			continue
		}
		for _, p := range group[1:] {
			if p.NewCategoryID != newest.NewCategoryID {
				conflict(p, "a more recent order chose "+newest.NewCategoryName)
			}
		}
		out = append(out, newest)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		if out[i].OrderID != out[j].OrderID {
			return out[i].OrderID < out[j].OrderID
		}
		return out[i].CacheKey < out[j].CacheKey
	})
	return out, skips
}

// Apply writes the proposals to the cache as source "learned". It never
// replaces a higher-ranked (user) entry.
func (s *Service) Apply(ctx context.Context, proposals []domain.Proposal) (ApplyResult, error) {
	var res ApplyResult
	for _, p := range proposals {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		written, err := s.Store.UpsertCachedCategoryPreserving(&storage.CategoryCacheEntry{
			CacheKey:     p.CacheKey,
			ItemName:     p.ItemName,
			CategoryID:   p.NewCategoryID,
			CategoryName: p.NewCategoryName,
			Source:       storage.CacheSourceLearned,
		})
		if err != nil {
			return res, fmt.Errorf("save learned category for %q: %w", p.ItemName, err)
		}
		if written {
			res.Written++
			s.logger().Info("Learned category", "item", p.ItemName, "category", p.NewCategoryName, "order_id", p.OrderID)
		} else {
			res.Preserved++
			s.logger().Debug("Kept higher-ranked cache entry", "item", p.ItemName)
		}
	}
	return res, nil
}

func toDomainRecord(rec storage.ProcessingRecord) domain.Record {
	dr := domain.Record{
		OrderID:      rec.OrderID,
		Provider:     rec.Provider,
		ProcessedAt:  rec.ProcessedAt,
		CategoryID:   rec.CategoryID,
		CategoryName: rec.CategoryName,
	}
	for _, it := range rec.Items {
		dr.Items = append(dr.Items, domain.RecordItem{Name: it.Name})
	}
	for _, sp := range rec.Splits {
		var splitItems []domain.RecordItem
		for _, it := range sp.Items {
			splitItems = append(splitItems, domain.RecordItem{Name: it.Name})
		}
		dr.Splits = append(dr.Splits, domain.RecordSplit{
			CategoryID:   sp.CategoryID,
			CategoryName: sp.CategoryName,
			Amount:       sp.Amount,
			Notes:        sp.Notes,
			Items:        splitItems,
		})
	}
	return dr
}

const batchPageLimit = 500

// MonarchAdapter adapts the real Monarch client to MonarchAPI.
type MonarchAdapter struct{ Client *monarch.Client }

// QueryTransactions pages through Transactions.Query().Between(start, end) so
// an entire lookback window is loaded without N+1 per-order lookups.
func (a MonarchAdapter) QueryTransactions(ctx context.Context, startDate, endDate time.Time) ([]*monarch.Transaction, error) {
	return paginateTransactions(ctx, func(ctx context.Context, offset, limit int) (*monarch.TransactionList, error) {
		return a.Client.Transactions.Query().
			Between(startDate, endDate).
			Limit(limit).
			Offset(offset).
			Execute(ctx)
	})
}

func paginateTransactions(
	ctx context.Context,
	fetchPage func(ctx context.Context, offset, limit int) (*monarch.TransactionList, error),
) ([]*monarch.Transaction, error) {
	var all []*monarch.Transaction
	offset := 0
	for {
		list, err := fetchPage(ctx, offset, batchPageLimit)
		if err != nil {
			return nil, err
		}
		if list == nil {
			break
		}
		for _, tx := range list.Transactions {
			if tx != nil && !tx.IsSplitTransaction {
				all = append(all, tx)
			}
		}
		if !list.HasMore || len(list.Transactions) == 0 {
			break
		}
		if list.NextOffset > offset {
			offset = list.NextOffset
		} else {
			offset += len(list.Transactions)
		}
	}
	return all, nil
}

// GetTransaction implements MonarchAPI.
func (a MonarchAdapter) GetTransaction(ctx context.Context, id string) (*monarch.TransactionDetails, error) {
	return a.Client.Transactions.Get(ctx, id)
}

// GetSplits implements MonarchAPI.
func (a MonarchAdapter) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	return a.Client.Transactions.GetSplits(ctx, id)
}

// ListCategories implements MonarchAPI.
func (a MonarchAdapter) ListCategories(ctx context.Context) ([]*monarch.TransactionCategory, error) {
	return a.Client.Transactions.Categories().List(ctx)
}
