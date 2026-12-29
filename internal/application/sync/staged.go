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
	MemberOrderIDs    []string
	Kind              handlers.ReviewKind
	TransactionID     string
	TransactionIDs    []string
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
// dry-run item. Optional Provider, Account, and Kind disambiguate items when a
// multi-target proposal or mixed purchase+refund order shares an order_id.
// Account uses *string so an explicit empty string ("") targets the unnamed
// default account while nil leaves account unconstrained.
type ItemOverrideInput struct {
	OrderID      string
	Provider     string
	Account      *string
	Kind         string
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

	txIDs := handlers.NormalizeTransactionIDs(req.TransactionIDs, req.Transaction)
	entry := StagedOrderEntry{
		OrderID:          req.Order.GetID(),
		MemberOrderIDs:   slices.Clone(req.MemberOrderIDs),
		Kind:             req.Kind,
		TransactionIDs:   txIDs,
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

	actionablePurchases := make(map[string]bool)
	// Map parent order_id -> actionable refund transaction IDs (empty string means
	// any transaction ID matches, e.g. when a test report omits TransactionID).
	actionableRefunds := make(map[string]map[string]bool)
	addActionableRefund := func(orderID, txnID string) {
		if orderID == "" {
			return
		}
		if actionableRefunds[orderID] == nil {
			actionableRefunds[orderID] = make(map[string]bool)
		}
		actionableRefunds[orderID][txnID] = true
	}
	groupAliases := make(map[string]string) // refund-group-... -> report groupKey
	for _, rep := range result.OrderReports {
		switch rep.Outcome {
		case OutcomeProcessed:
			actionablePurchases[rep.OrderID] = true
		case OutcomeRefund:
			addActionableRefund(rep.OrderID, rep.TransactionID)
		case OutcomeRefundGroup:
			if !rep.OrderDate.IsZero() {
				viewID := fmt.Sprintf("refund-group-%s-$%.2f", rep.OrderDate.Format("2006-01-02"), rep.OrderTotal)
				groupAliases[viewID] = rep.OrderID
			}
		}
		for _, rf := range rep.Refunds {
			if rf.Outcome == OutcomeRefund {
				addActionableRefund(rf.OrderID, rf.TransactionID)
			}
		}
	}

	// Single Amazon return entries use "amazon-refund:<RMAID>" at the review gate,
	// while OrderReport.OrderID is the parent purchase order ID (record.OrderID).
	amazonRefundParent := make(map[string]string, len(r.amazonReturns))
	for _, rec := range r.amazonReturns {
		refundID := amazonprovider.NewRefundOrder(rec).GetID()
		amazonRefundParent[refundID] = rec.OrderID
	}

	matchesActionableRefund := func(parentID, txnID string) bool {
		txns, ok := actionableRefunds[parentID]
		if !ok {
			return false
		}
		return txns[txnID] || txns[""]
	}

	keptEntries := make([]StagedOrderEntry, 0, len(r.entries))
	entryOrderIDs := make(map[string]bool, len(r.entries))
	keptReturnIDs := make(map[string]bool, len(r.entries))
	fallbackGroupViewIDs := make(map[string]bool)
	requiredOrderIDs := make(map[string]bool, len(r.entries))
	for _, entry := range r.entries {
		keep := false
		switch entry.Kind {
		case handlers.ReviewKindOrder:
			keep = actionablePurchases[entry.OrderID]
			if keep {
				requiredOrderIDs[entry.OrderID] = true
			}
		case handlers.ReviewKindRefund:
			if alias, ok := groupAliases[entry.OrderID]; ok {
				keep = true
				if alias != "" && alias != entry.OrderID {
					entry.AliasOrderIDs = []string{alias}
				}
				if len(entry.MemberOrderIDs) > 0 {
					for _, memberID := range entry.MemberOrderIDs {
						keptReturnIDs[memberID] = true
					}
				} else {
					fallbackGroupViewIDs[entry.OrderID] = true
				}
			} else if strings.HasSuffix(entry.OrderID, "#refund") {
				parentID := strings.TrimSuffix(entry.OrderID, "#refund")
				if matchesActionableRefund(parentID, entry.TransactionID) {
					keep = true
					// Walmart inline/refund-only handlers execute inside WalmartHandler.ProcessOrder(parentOrder).
					requiredOrderIDs[parentID] = true
					if parentID != "" && parentID != entry.OrderID {
						entry.AliasOrderIDs = []string{parentID}
					}
				}
			} else if parentID, ok := amazonRefundParent[entry.OrderID]; ok {
				if matchesActionableRefund(parentID, entry.TransactionID) || matchesActionableRefund(entry.OrderID, entry.TransactionID) {
					keep = true
					keptReturnIDs[entry.OrderID] = true
					if parentID != "" && parentID != entry.OrderID {
						entry.AliasOrderIDs = []string{parentID}
					}
				}
			} else if matchesActionableRefund(entry.OrderID, entry.TransactionID) {
				keep = true
				requiredOrderIDs[entry.OrderID] = true
			}
		default:
			keep = actionablePurchases[entry.OrderID]
			if keep {
				requiredOrderIDs[entry.OrderID] = true
			}
		}
		if !keep {
			continue
		}
		keptEntries = append(keptEntries, entry)
		entryOrderIDs[entry.OrderID] = true
	}
	if len(keptEntries) == 0 {
		return nil
	}

	var keptReturns []amazonprovider.ReturnRecord
	if len(r.amazonReturns) > 0 {
		for _, rec := range r.amazonReturns {
			refundID := amazonprovider.NewRefundOrder(rec).GetID()
			if keptReturnIDs[refundID] {
				keptReturns = append(keptReturns, rec)
				continue
			}
			if len(fallbackGroupViewIDs) > 0 && rec.RefundIssuedAt != nil {
				viewID := fmt.Sprintf("refund-group-%s-$%.2f", rec.RefundIssuedAt.Format("2006-01-02"), rec.BankRefundAmount())
				if fallbackGroupViewIDs[viewID] {
					keptReturns = append(keptReturns, rec)
				}
			}
		}
	}

	// When the dry-run targeted a specific order_id (e.g., an already-processed
	// Amazon purchase with an actionable return), retain that purchase order so
	// replay GetOrderDetails succeeds without contacting the retailer.
	if r.orderID != "" {
		requiredOrderIDs[r.orderID] = true
	}

	keptOrders := make([]providers.Order, 0, len(r.orders))
	for _, o := range r.orders {
		if o != nil && (entryOrderIDs[o.GetID()] || requiredOrderIDs[o.GetID()]) {
			keptOrders = append(keptOrders, o)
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
		MemberOrderIDs   []string   `json:"member_order_ids,omitempty"`
		Kind             string     `json:"kind"`
		TransactionID    string     `json:"txn_id"`
		TransactionIDs   []string   `json:"txn_ids,omitempty"`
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
				MemberOrderIDs:   slices.Clone(e.MemberOrderIDs),
				Kind:             string(e.Kind),
				TransactionID:    e.TransactionID,
				TransactionIDs:   slices.Clone(e.TransactionIDs),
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
		providerFilter := strings.ToLower(strings.TrimSpace(raw.Provider))
		hasAccountFilter := raw.Account != nil
		accountFilter := ""
		if hasAccountFilter {
			accountFilter = strings.TrimSpace(*raw.Account)
		}
		kindFilter := strings.ToLower(strings.TrimSpace(raw.Kind))
		itemName := strings.TrimSpace(raw.ItemName)
		catID := strings.TrimSpace(raw.CategoryID)
		if orderID == "" {
			return nil, fmt.Errorf("%w: override[%d] order_id is required", ErrInvalidOverride, i)
		}
		if kindFilter != "" && kindFilter != string(handlers.ReviewKindOrder) && kindFilter != string(handlers.ReviewKindRefund) {
			return nil, fmt.Errorf("%w: override[%d] kind %q must be %q or %q", ErrInvalidOverride, i, raw.Kind, handlers.ReviewKindOrder, handlers.ReviewKindRefund)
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
			if providerFilter != "" && !strings.EqualFold(t.Target.Provider, providerFilter) {
				continue
			}
			if hasAccountFilter && t.Target.Account != accountFilter {
				continue
			}
			for ei := range t.Entries {
				e := &t.Entries[ei]
				if kindFilter != "" && string(e.Kind) != kindFilter {
					continue
				}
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
			hint := "specify item_index"
			if raw.ItemIndex != nil {
				hint = "specify provider, account, or kind"
			}
			return nil, fmt.Errorf("%w: override[%d] item %q is ambiguous in order %q; %s", ErrInvalidOverride, i, itemName, orderID, hint)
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
	rev         *stagedApplyReviewer
}

// AllEntriesApplied reports whether every staged order/refund entry in this
// target reached the replay review gate and was approved (false when any staged
// order was skipped before review, e.g. already split in Monarch).
func (r StagedReplay) AllEntriesApplied() bool {
	if r.rev == nil {
		return false
	}
	r.rev.mu.Lock()
	defer r.rev.mu.Unlock()
	if len(r.rev.approvedEntries) == 0 {
		return false
	}
	for _, ok := range r.rev.approvedEntries {
		if !ok {
			return false
		}
	}
	return true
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
		approvedEntries:  make([]bool, len(data.Entries)),
	}

	return StagedReplay{
		Provider:    provider,
		Categorizer: cat,
		Reviewer:    rev.review,
		rev:         rev,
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
	approvedEntries  []bool
}

func (r *stagedApplyReviewer) review(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
	if req.Order == nil || req.Result == nil || req.Transaction == nil {
		return handlers.ReviewDecision{}, fmt.Errorf("%w: missing order, split result, or Monarch transaction", ErrStagedProposalDrift)
	}

	liveIDs := handlers.NormalizeTransactionIDs(req.TransactionIDs, req.Transaction)

	r.mu.Lock()
	entryIdx := -1
	// Prefer an unused entry whose transaction set also matches (handles orders
	// with multiple same-item refund charges deterministically).
	for i := range r.entries {
		if r.usedEntries[i] {
			continue
		}
		e := &r.entries[i]
		if e.OrderID == req.Order.GetID() && e.Kind == req.Kind && itemsMatchSignature(e.Items, req.Result.Items) {
			stagedIDs := handlers.NormalizeTransactionIDs(e.TransactionIDs, nil)
			if len(stagedIDs) == 0 && e.TransactionID != "" {
				stagedIDs = []string{e.TransactionID}
			}
			if slices.Equal(stagedIDs, liveIDs) {
				entryIdx = i
				r.usedEntries[i] = true
				break
			}
		}
	}
	if entryIdx < 0 {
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
	stagedIDs := handlers.NormalizeTransactionIDs(entry.TransactionIDs, nil)
	if len(stagedIDs) == 0 && entry.TransactionID != "" {
		stagedIDs = []string{entry.TransactionID}
	}
	if len(stagedIDs) > 0 && !slices.Equal(stagedIDs, liveIDs) {
		return handlers.ReviewDecision{}, fmt.Errorf(
			"%w: order %s matched different Monarch transaction set (staged %v, live %v)",
			ErrStagedProposalDrift, entry.OrderID, stagedIDs, liveIDs,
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

	liveCats := make(map[string]string, len(req.Categories))
	for _, cat := range req.Categories {
		liveCats[cat.ID] = cat.Name
	}

	finalCats := slices.Clone(entry.Categorizations)
	entryOverrides := r.overridesByEntry[entryIdx]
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

	// Validate every non-empty final category (including unchanged staged items)
	// against live Monarch categories so disabled/deleted categories fail before
	// writing, while still allowing an eligible override above to replace one.
	if len(liveCats) > 0 {
		for i := range finalCats {
			catID := strings.TrimSpace(finalCats[i].CategoryID)
			if catID == "" {
				continue
			}
			liveName, ok := liveCats[catID]
			if !ok {
				return handlers.ReviewDecision{}, fmt.Errorf(
					"%w: staged category %q for item %q is no longer eligible in Monarch",
					ErrStagedProposalDrift, catID, finalCats[i].ItemName,
				)
			}
			finalCats[i].CategoryName = liveName
		}
	}

	r.mu.Lock()
	r.approvedEntries[entryIdx] = true
	r.mu.Unlock()

	return handlers.ReviewDecision{
		Action:          handlers.ReviewApprove,
		Categorizations: finalCats,
		SaveOverrides:   len(entryOverrides) > 0 && r.saveOverrides,
	}, nil
}

func cents(amount float64) int64 {
	return int64(math.Round(amount * 100))
}
