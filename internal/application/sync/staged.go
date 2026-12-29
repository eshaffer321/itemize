package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
)

var (
	// ErrInvalidOverride indicates a caller-supplied item category override does
	// not match a staged order/item or targets an invalid/ineligible category.
	ErrInvalidOverride = errors.New("invalid category override")
	// ErrStagedProposalDrift indicates live Monarch state no longer matches the
	// transaction or items previewed during dry-run staging.
	ErrStagedProposalDrift = errors.New("staged dry-run proposal drifted from live Monarch state")
)

// StagedOrderEntry captures one actionable order or refund categorization
// previewed during a dry-run sync so it can be replayed with optional user
// overrides without re-scraping the retailer or re-calling the LLM.
type StagedOrderEntry struct {
	OrderID           string
	AliasOrderIDs     []string
	Kind              handlers.ReviewKind
	TransactionID     string
	TransactionAmount float64
	TransactionCount  int
	Consolidating     bool
	Items             []categorizer.Item
	Categorizations   []categorizer.ItemCategorization
}

// StagedTargetData holds the actionable dry-run snapshot for a single target.
type StagedTargetData struct {
	Target              targets.Target
	ProviderName        string
	ProviderDisplayName string
	Force               bool
	NoCache             bool
	OrderID             string
	Orders              []providers.Order
	AmazonReturns       []amazonprovider.ReturnRecord
	Entries             []StagedOrderEntry
	Categories          []categorizer.Category
}

// ItemOverrideInput describes one user-supplied category override for a staged
// dry-run item.
type ItemOverrideInput struct {
	OrderID      string
	ItemName     string
	ItemIndex    *int
	CategoryID   string
	CategoryName string
}

// ResolvedOverride maps a validated ItemOverrideInput onto an exact staged
// (target, entry, item) coordinate.
type ResolvedOverride struct {
	TargetIdx    int
	EntryIdx     int
	ItemIdx      int
	CategoryID   string
	CategoryName string
}

// StageRecorder observes a dry-run sync target through Orchestrator's
// OnOrdersFetched and ReviewFunc hooks without altering dry-run behavior.
type StageRecorder struct {
	mu                  sync.Mutex
	target              targets.Target
	providerName        string
	providerDisplayName string
	force               bool
	noCache             bool
	orderID             string
	orders              []providers.Order
	amazonReturns       []amazonprovider.ReturnRecord
	entries             []StagedOrderEntry
	categories          []categorizer.Category
}

// NewStageRecorder creates a recorder for one dry-run target.
func NewStageRecorder(target targets.Target, force, noCache bool, orderID string) *StageRecorder {
	return &StageRecorder{
		target:  target,
		force:   force,
		noCache: noCache,
		orderID: orderID,
	}
}

// SetProvider records the concrete provider's canonical and display names.
func (r *StageRecorder) SetProvider(p providers.OrderProvider) {
	if r == nil || p == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providerName = p.Name()
	r.providerDisplayName = p.DisplayName()
}

// OnOrdersFetched captures fetched provider orders and optional Amazon returns.
func (r *StageRecorder) OnOrdersFetched(orders []providers.Order, returns []amazonprovider.ReturnRecord) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orders = slices.Clone(orders)
	r.amazonReturns = slices.Clone(returns)
}

// ReviewFunc observes each handler review gate during dry-run and approves
// without edits so dry-run behavior remains unchanged.
func (r *StageRecorder) ReviewFunc(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
	if r == nil || req.Order == nil || req.Result == nil {
		return handlers.ReviewDecision{Action: handlers.ReviewApprove}, nil
	}

	entry := StagedOrderEntry{
		OrderID:          req.Order.GetID(),
		Kind:             req.Kind,
		TransactionCount: req.TransactionCount,
		Consolidating:    req.Consolidating,
		Items:            slices.Clone(req.Result.Items),
		Categorizations:  slices.Clone(req.Result.Categorizations),
	}
	if req.Transaction != nil {
		entry.TransactionID = req.Transaction.ID
		entry.TransactionAmount = req.Transaction.Amount
	}

	r.mu.Lock()
	r.entries = append(r.entries, entry)
	if len(r.categories) == 0 && len(req.Categories) > 0 {
		r.categories = slices.Clone(req.Categories)
	}
	r.mu.Unlock()

	return handlers.ReviewDecision{Action: handlers.ReviewApprove}, nil
}

// Finalize filters captured orders, returns, and entries to those that finished
// with an actionable dry-run outcome. Returns nil when nothing is actionable.
func (r *StageRecorder) Finalize(result *Result) *StagedTargetData {
	if r == nil || result == nil {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.entries) == 0 {
		return nil
	}

	actionableIDs := make(map[string]bool)
	groupAliases := make(map[string]string) // refund-group-... -> report groupKey
	for _, rep := range result.OrderReports {
		switch rep.Outcome {
		case OutcomeProcessed, OutcomeRefund:
			actionableIDs[rep.OrderID] = true
		case OutcomeRefundGroup:
			actionableIDs[rep.OrderID] = true
			if !rep.OrderDate.IsZero() {
				viewID := fmt.Sprintf("refund-group-%s-$%.2f", rep.OrderDate.Format("2006-01-02"), rep.OrderTotal)
				actionableIDs[viewID] = true
				groupAliases[viewID] = rep.OrderID
			}
		}
		for _, rf := range rep.Refunds {
			if rf.Outcome == OutcomeRefund {
				actionableIDs[rf.OrderID] = true
			}
		}
	}

	keptEntries := make([]StagedOrderEntry, 0, len(r.entries))
	entryOrderIDs := make(map[string]bool, len(r.entries))
	hasRefundGroup := false
	for _, entry := range r.entries {
		if !actionableIDs[entry.OrderID] {
			continue
		}
		if alias, ok := groupAliases[entry.OrderID]; ok && alias != "" && alias != entry.OrderID {
			entry.AliasOrderIDs = []string{alias}
			hasRefundGroup = true
		}
		keptEntries = append(keptEntries, entry)
		entryOrderIDs[entry.OrderID] = true
	}
	if len(keptEntries) == 0 {
		return nil
	}

	keptOrders := make([]providers.Order, 0, len(r.orders))
	for _, o := range r.orders {
		if o != nil && entryOrderIDs[o.GetID()] {
			keptOrders = append(keptOrders, o)
		}
	}

	var keptReturns []amazonprovider.ReturnRecord
	if len(r.amazonReturns) > 0 {
		for _, rec := range r.amazonReturns {
			refundID := amazonprovider.NewRefundOrder(rec).GetID()
			if entryOrderIDs[refundID] {
				keptReturns = append(keptReturns, rec)
				continue
			}
			if hasRefundGroup && rec.RefundIssuedAt != nil {
				viewID := fmt.Sprintf("refund-group-%s-$%.2f", rec.RefundIssuedAt.Format("2006-01-02"), rec.BankRefundAmount())
				if entryOrderIDs[viewID] {
					keptReturns = append(keptReturns, rec)
				}
			}
		}
	}

	providerName := r.providerName
	if providerName == "" {
		providerName = r.target.Provider
	}
	displayName := r.providerDisplayName
	if displayName == "" {
		displayName = r.target.DisplayName
	}

	return &StagedTargetData{
		Target:              r.target,
		ProviderName:        providerName,
		ProviderDisplayName: displayName,
		Force:               r.force,
		NoCache:             r.noCache,
		OrderID:             r.orderID,
		Orders:              keptOrders,
		AmazonReturns:       keptReturns,
		Entries:             keptEntries,
		Categories:          slices.Clone(r.categories),
	}
}

// CountStagedOrders counts actionable staged entries across targets.
func CountStagedOrders(stagedTargets []StagedTargetData) int {
	total := 0
	for i := range stagedTargets {
		total += len(stagedTargets[i].Entries)
	}
	return total
}

// ComputeProposalHash computes a deterministic SHA-256 fingerprint over a
// staged dry-run proposal's identity, targets, transactions, items, and
// previewed categorizations.
func ComputeProposalHash(jobID, provider, account string, force, noCache bool, stagedTargets []StagedTargetData) string {
	type hashItem struct {
		Name       string `json:"name"`
		SKU        string `json:"sku"`
		Quantity   int    `json:"qty"`
		PriceCents int64  `json:"price_cents"`
		CategoryID string `json:"category_id"`
		Source     string `json:"source"`
	}
	type hashEntry struct {
		OrderID          string     `json:"order_id"`
		Kind             string     `json:"kind"`
		TransactionID    string     `json:"txn_id"`
		AmountCents      int64      `json:"amount_cents"`
		TransactionCount int        `json:"txn_count"`
		Consolidating    bool       `json:"consolidating"`
		Items            []hashItem `json:"items"`
	}
	type hashTarget struct {
		Provider string      `json:"provider"`
		Account  string      `json:"account"`
		Entries  []hashEntry `json:"entries"`
	}
	type hashPayload struct {
		JobID    string       `json:"job_id"`
		Provider string       `json:"provider"`
		Account  string       `json:"account"`
		Force    bool         `json:"force"`
		NoCache  bool         `json:"no_cache"`
		Targets  []hashTarget `json:"targets"`
	}

	payload := hashPayload{
		JobID:    jobID,
		Provider: provider,
		Account:  account,
		Force:    force,
		NoCache:  noCache,
		Targets:  make([]hashTarget, 0, len(stagedTargets)),
	}
	for _, t := range stagedTargets {
		ht := hashTarget{
			Provider: t.Target.Provider,
			Account:  t.Target.Account,
			Entries:  make([]hashEntry, 0, len(t.Entries)),
		}
		for _, e := range t.Entries {
			he := hashEntry{
				OrderID:          e.OrderID,
				Kind:             string(e.Kind),
				TransactionID:    e.TransactionID,
				AmountCents:      cents(e.TransactionAmount),
				TransactionCount: e.TransactionCount,
				Consolidating:    e.Consolidating,
				Items:            make([]hashItem, 0, len(e.Items)),
			}
			for i, it := range e.Items {
				catID := ""
				src := ""
				if i < len(e.Categorizations) {
					catID = e.Categorizations[i].CategoryID
					src = e.Categorizations[i].Source
				}
				he.Items = append(he.Items, hashItem{
					Name:       it.Name,
					SKU:        it.SKU,
					Quantity:   it.Quantity,
					PriceCents: cents(it.Price),
					CategoryID: catID,
					Source:     src,
				})
			}
			ht.Entries = append(ht.Entries, he)
		}
		payload.Targets = append(payload.Targets, ht)
	}

	encoded, _ := json.Marshal(payload)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// ValidateOverrides validates every requested item override against staged
// targets and their captured eligible Monarch categories, returning resolved
// coordinates or an error wrapping ErrInvalidOverride.
func ValidateOverrides(stagedTargets []StagedTargetData, overrides []ItemOverrideInput) ([]ResolvedOverride, error) {
	if len(overrides) == 0 {
		return nil, nil
	}

	type overrideCoord struct {
		targetIdx int
		entryIdx  int
		itemIdx   int
	}
	seen := make(map[overrideCoord]struct{}, len(overrides))
	resolved := make([]ResolvedOverride, 0, len(overrides))

	for i, raw := range overrides {
		orderID := strings.TrimSpace(raw.OrderID)
		itemName := strings.TrimSpace(raw.ItemName)
		catID := strings.TrimSpace(raw.CategoryID)
		if orderID == "" {
			return nil, fmt.Errorf("%w: override[%d] order_id is required", ErrInvalidOverride, i)
		}
		if itemName == "" && raw.ItemIndex == nil {
			return nil, fmt.Errorf("%w: override[%d] item_name or item_index is required", ErrInvalidOverride, i)
		}
		if catID == "" {
			return nil, fmt.Errorf("%w: override[%d] category_id is required", ErrInvalidOverride, i)
		}

		// Find matching staged entries for orderID across targets.
		type candidate struct {
			targetIdx int
			entryIdx  int
			itemIdx   int
			catName   string
		}
		var matches []candidate
		orderFound := false

		for ti := range stagedTargets {
			t := &stagedTargets[ti]
			for ei := range t.Entries {
				e := &t.Entries[ei]
				if !entryMatchesOrderID(e, orderID) {
					continue
				}
				orderFound = true

				catName, catOK := lookupEligibleCategory(t.Categories, catID)
				if !catOK {
					return nil, fmt.Errorf("%w: override[%d] category_id %q is not an eligible Monarch category", ErrInvalidOverride, i, catID)
				}

				if raw.ItemIndex != nil {
					idx := *raw.ItemIndex
					if idx < 0 || idx >= len(e.Items) {
						continue
					}
					if itemName != "" && !strings.EqualFold(strings.TrimSpace(e.Items[idx].Name), itemName) {
						continue
					}
					matches = append(matches, candidate{targetIdx: ti, entryIdx: ei, itemIdx: idx, catName: catName})
					continue
				}

				for ii, it := range e.Items {
					if strings.EqualFold(strings.TrimSpace(it.Name), itemName) {
						matches = append(matches, candidate{targetIdx: ti, entryIdx: ei, itemIdx: ii, catName: catName})
					}
				}
			}
		}

		if !orderFound {
			return nil, fmt.Errorf("%w: override[%d] order_id %q is not in this staged proposal", ErrInvalidOverride, i, orderID)
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("%w: override[%d] item %q not found in staged order %q", ErrInvalidOverride, i, itemName, orderID)
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("%w: override[%d] item %q is ambiguous in order %q; specify item_index", ErrInvalidOverride, i, itemName, orderID)
		}

		m := matches[0]
		coord := overrideCoord{targetIdx: m.targetIdx, entryIdx: m.entryIdx, itemIdx: m.itemIdx}
		if _, dup := seen[coord]; dup {
			return nil, fmt.Errorf("%w: duplicate override for order %q item index %d", ErrInvalidOverride, orderID, m.itemIdx)
		}
		seen[coord] = struct{}{}

		catName := strings.TrimSpace(raw.CategoryName)
		if m.catName != "" {
			catName = m.catName
		}
		resolved = append(resolved, ResolvedOverride{
			TargetIdx:    m.targetIdx,
			EntryIdx:     m.entryIdx,
			ItemIdx:      m.itemIdx,
			CategoryID:   catID,
			CategoryName: catName,
		})
	}

	return resolved, nil
}

func entryMatchesOrderID(e *StagedOrderEntry, orderID string) bool {
	if e.OrderID == orderID {
		return true
	}
	return slices.Contains(e.AliasOrderIDs, orderID)
}

func lookupEligibleCategory(cats []categorizer.Category, catID string) (string, bool) {
	for _, c := range cats {
		if c.ID == catID {
			return c.Name, true
		}
	}
	return "", false
}

// StagedReplay bundles the replay provider, zero-LLM categorizer, and
// drift-verifying override reviewer for executing one staged target against
// live Monarch through Orchestrator.Run.
type StagedReplay struct {
	Provider    providers.OrderProvider
	Categorizer splitter.Categorizer
	Reviewer    handlers.ReviewFunc
}

// BuildStagedReplay builds the replay collaborators for one StagedTargetData.
func BuildStagedReplay(
	data StagedTargetData,
	targetIdx int,
	overrides []ResolvedOverride,
	saveOverrides bool,
) StagedReplay {
	baseProvider := &stagedOrderProvider{
		name:        data.ProviderName,
		displayName: data.ProviderDisplayName,
		orders:      slices.Clone(data.Orders),
	}
	var provider providers.OrderProvider = baseProvider
	if len(data.AmazonReturns) > 0 {
		provider = &stagedAmazonOrderProvider{
			stagedOrderProvider: baseProvider,
			returns:             slices.Clone(data.AmazonReturns),
		}
	}

	overridesByEntry := make(map[int]map[int]ResolvedOverride)
	for _, ov := range overrides {
		if ov.TargetIdx != targetIdx {
			continue
		}
		if overridesByEntry[ov.EntryIdx] == nil {
			overridesByEntry[ov.EntryIdx] = make(map[int]ResolvedOverride)
		}
		overridesByEntry[ov.EntryIdx][ov.ItemIdx] = ov
	}

	cat := &stagedCategorizer{entries: data.Entries}
	rev := &stagedApplyReviewer{
		entries:          data.Entries,
		overridesByEntry: overridesByEntry,
		saveOverrides:    saveOverrides,
		usedEntries:      make([]bool, len(data.Entries)),
	}

	return StagedReplay{
		Provider:    provider,
		Categorizer: cat,
		Reviewer:    rev.review,
	}
}

type stagedOrderProvider struct {
	name        string
	displayName string
	orders      []providers.Order
}

func (p *stagedOrderProvider) Name() string        { return p.name }
func (p *stagedOrderProvider) DisplayName() string { return p.displayName }
func (p *stagedOrderProvider) HealthCheck(context.Context) error {
	return nil
}

func (p *stagedOrderProvider) FetchOrders(_ context.Context, _ providers.FetchOptions) (providers.FetchResult, error) {
	return providers.FetchResult{Orders: slices.Clone(p.orders)}, nil
}

func (p *stagedOrderProvider) GetOrderDetails(_ context.Context, orderID string) (providers.Order, error) {
	for _, o := range p.orders {
		if o != nil && o.GetID() == orderID {
			return o, nil
		}
	}
	return nil, fmt.Errorf("%w: staged order %s not found", ErrStagedProposalDrift, orderID)
}

type stagedAmazonOrderProvider struct {
	*stagedOrderProvider
	returns []amazonprovider.ReturnRecord
}

func (p *stagedAmazonOrderProvider) FetchReturns(context.Context) ([]amazonprovider.ReturnRecord, error) {
	return slices.Clone(p.returns), nil
}

type stagedCategorizer struct {
	mu      sync.Mutex
	entries []StagedOrderEntry
}

func (c *stagedCategorizer) CategorizeItems(
	ctx context.Context,
	items []categorizer.Item,
	_ []categorizer.Category,
) (*categorizer.CategorizationResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	orderID := auditOrderID(ctx)
	if orderID != "" {
		for _, e := range c.entries {
			if e.OrderID == orderID && itemsMatchSignature(e.Items, items) {
				return &categorizer.CategorizationResult{
					Categorizations: slices.Clone(e.Categorizations),
				}, nil
			}
		}
	}

	// Fallback for refund-group sub-calls (where each return item is categorized
	// individually before the group gate) or providers whose handler re-slices items.
	for _, e := range c.entries {
		if itemsMatchSignature(e.Items, items) {
			return &categorizer.CategorizationResult{
				Categorizations: slices.Clone(e.Categorizations),
			}, nil
		}
	}
	if len(items) == 1 {
		target := items[0]
		for _, e := range c.entries {
			if !strings.HasPrefix(e.OrderID, "refund-group-") {
				continue
			}
			for i, stagedItem := range e.Items {
				if i < len(e.Categorizations) &&
					stagedItem.Name == target.Name &&
					cents(stagedItem.Price) == cents(target.Price) {
					return &categorizer.CategorizationResult{
						Categorizations: []categorizer.ItemCategorization{e.Categorizations[i]},
					}, nil
				}
			}
		}
	}

	return nil, fmt.Errorf("%w: no staged categorization found for order %q (%d items)", ErrStagedProposalDrift, orderID, len(items))
}

func itemsMatchSignature(a, b []categorizer.Item) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || cents(a[i].Price) != cents(b[i].Price) {
			return false
		}
	}
	return true
}

type stagedApplyReviewer struct {
	mu               sync.Mutex
	entries          []StagedOrderEntry
	overridesByEntry map[int]map[int]ResolvedOverride
	saveOverrides    bool
	usedEntries      []bool
}

func (r *stagedApplyReviewer) review(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
	if req.Order == nil || req.Result == nil || req.Transaction == nil {
		return handlers.ReviewDecision{}, fmt.Errorf("%w: missing order, split result, or Monarch transaction", ErrStagedProposalDrift)
	}

	r.mu.Lock()
	entryIdx := -1
	for i := range r.entries {
		if r.usedEntries[i] {
			continue
		}
		e := &r.entries[i]
		if e.OrderID == req.Order.GetID() && e.Kind == req.Kind && itemsMatchSignature(e.Items, req.Result.Items) {
			entryIdx = i
			r.usedEntries[i] = true
			break
		}
	}
	r.mu.Unlock()

	if entryIdx < 0 {
		return handlers.ReviewDecision{}, fmt.Errorf("%w: unexpected %s %q not present in staged dry-run proposal", ErrStagedProposalDrift, req.Kind, req.Order.GetID())
	}

	entry := r.entries[entryIdx]
	if entry.Consolidating != req.Consolidating || entry.TransactionCount != req.TransactionCount {
		return handlers.ReviewDecision{}, fmt.Errorf(
			"%w: order %s transaction count changed since dry-run (staged %d, live %d)",
			ErrStagedProposalDrift, entry.OrderID, entry.TransactionCount, req.TransactionCount,
		)
	}
	if !entry.Consolidating && entry.TransactionID != "" && req.Transaction.ID != entry.TransactionID {
		return handlers.ReviewDecision{}, fmt.Errorf(
			"%w: order %s matched different Monarch transaction (staged %s, live %s)",
			ErrStagedProposalDrift, entry.OrderID, entry.TransactionID, req.Transaction.ID,
		)
	}
	if math.Abs(req.Transaction.Amount-entry.TransactionAmount) > 0.01 {
		return handlers.ReviewDecision{}, fmt.Errorf(
			"%w: order %s Monarch transaction amount changed (staged %.2f, live %.2f)",
			ErrStagedProposalDrift, entry.OrderID, entry.TransactionAmount, req.Transaction.Amount,
		)
	}
	if len(req.Result.Categorizations) != len(entry.Categorizations) {
		return handlers.ReviewDecision{}, fmt.Errorf(
			"%w: order %s item count changed since dry-run (staged %d, live %d)",
			ErrStagedProposalDrift, entry.OrderID, len(entry.Categorizations), len(req.Result.Categorizations),
		)
	}

	entryOverrides := r.overridesByEntry[entryIdx]
	if len(entryOverrides) == 0 {
		return handlers.ReviewDecision{
			Action:          handlers.ReviewApprove,
			Categorizations: slices.Clone(entry.Categorizations),
			SaveOverrides:   false,
		}, nil
	}

	liveCats := make(map[string]string, len(req.Categories))
	for _, cat := range req.Categories {
		liveCats[cat.ID] = cat.Name
	}

	finalCats := slices.Clone(entry.Categorizations)
	for itemIdx, ov := range entryOverrides {
		liveName, ok := liveCats[ov.CategoryID]
		if !ok {
			return handlers.ReviewDecision{}, fmt.Errorf(
				"%w: override category %q is no longer eligible in Monarch",
				ErrStagedProposalDrift, ov.CategoryID,
			)
		}
		finalCats[itemIdx].CategoryID = ov.CategoryID
		finalCats[itemIdx].CategoryName = liveName
		finalCats[itemIdx].Source = categorizer.SourceUser
		finalCats[itemIdx].Confidence = 1.0
		finalCats[itemIdx].NeedsReview = false
		finalCats[itemIdx].CacheSource = ""
	}

	return handlers.ReviewDecision{
		Action:          handlers.ReviewApprove,
		Categorizations: finalCats,
		SaveOverrides:   r.saveOverrides,
	}, nil
}

func cents(amount float64) int64 {
	return int64(math.Round(amount * 100))
}
