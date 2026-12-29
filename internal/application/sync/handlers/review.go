package handlers

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// LowConfidenceThreshold is the confidence below which an LLM categorization
// is considered worth a human look (used by -review-low).
const LowConfidenceThreshold = 0.75

// Skip reasons produced by interactive review.
// They are not errors: the order stays unprocessed so a later run can pick it up again.
const (
	SkipReasonUser = "skipped by user"
	SkipReasonQuit = "review quit by user"
)

// ReviewAction is the user's decision about a proposed categorization.
type ReviewAction int

const (
	// ReviewApprove writes the (possibly edited) proposal to Monarch.
	ReviewApprove ReviewAction = iota
	// ReviewSkip leaves Monarch untouched and does not mark the order processed.
	ReviewSkip
	// ReviewQuit is like skip but also stops processing further orders.
	ReviewQuit
)

// ReviewKind labels what is being reviewed so the UI can show context.
type ReviewKind string

const (
	ReviewKindOrder  ReviewKind = "order"
	ReviewKindRefund ReviewKind = "refund"
)

// ReviewRequest describes a proposed categorization awaiting a decision.
type ReviewRequest struct {
	Order       providers.Order
	Transaction *monarch.Transaction // preview transaction when charges are not yet consolidated
	// TransactionIDs lists the sorted unique Monarch transaction IDs backing
	// this order or refund (including every charge to be consolidated).
	TransactionIDs []string
	// MemberOrderIDs lists the constituent order/refund IDs for grouped reviews
	// (e.g., each "amazon-refund:<RMAID>" inside an Amazon refund group).
	MemberOrderIDs []string
	Result         *splitter.SplitResult
	Categories     []categorizer.Category
	Kind           ReviewKind
	// Consolidating is true when approving will merge several Monarch
	// transactions into one (amounts are finalized after consolidation).
	Consolidating bool
	// TransactionCount is the number of Monarch transactions backing this order.
	TransactionCount int
	DryRun           bool
	ReviewThreshold  float64
}

// ItemOverride records one item the user moved to another category.
type ItemOverride struct {
	ItemName     string
	CategoryID   string
	CategoryName string
}

// ReviewDecision is the reviewer's answer.
type ReviewDecision struct {
	Action ReviewAction
	// Categorizations are the final per-item categories (same length/order as
	// Result.Categorizations). Only consulted for ReviewApprove.
	Categorizations []categorizer.ItemCategorization
	// SaveOverrides asks the orchestrator to persist edited items to the
	// categorization cache (source "user") after the Monarch write succeeds.
	// When SaveByIndex is provided, per-index choices override this default.
	SaveOverrides bool
	// SaveByIndex optionally records per-item save choices across multiple
	// interactive [e]dit passes so answering "n" on item 1 and "y" on item 2
	// saves only item 2 while evicting any fresh LLM guess for item 1.
	SaveByIndex map[int]bool
}

// ReviewFunc lets a front end (terminal, tests) approve, edit, skip or quit.
// The sync application layer never touches terminal I/O directly.
type ReviewFunc func(ctx context.Context, req ReviewRequest) (ReviewDecision, error)

// ReviewPolicy controls which orders are shown to the reviewer.
type ReviewPolicy struct {
	// OnlyLowConfidence limits review to orders with an LLM-sourced item below
	// ReviewThreshold (or LowConfidenceThreshold when <= 0). When false every order is reviewed.
	OnlyLowConfidence bool
	ReviewThreshold   float64
}

// ReviewOutcome is attached to a ProcessResult when a review took place.
type ReviewOutcome struct {
	Action        ReviewAction
	Overrides     []ItemOverride
	SaveOverrides bool
	// LLMItems lists items whose fresh LLM guess was written to the cache
	// during categorization; used to roll those guesses back on skip/quit.
	LLMItems []string
	// EditedItems lists every item the user changed (saved or not).
	EditedItems []string
	// EvictItems lists edited items the user chose NOT to save, whose fresh
	// LLM cache guess must be evicted after approval.
	EvictItems []string
}

// approvedSplit carries categorizations approved before consolidation so the
// post-consolidation split reuses them instead of calling the LLM again.
type approvedSplit struct {
	items           []categorizer.Item
	categorizations []categorizer.ItemCategorization
	review          *ReviewOutcome
}

type approvedKey struct{}

func withApproved(ctx context.Context, a *approvedSplit) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, approvedKey{}, a)
}

func approvedFrom(ctx context.Context) *approvedSplit {
	a, _ := ctx.Value(approvedKey{}).(*approvedSplit)
	return a
}

// reviewer is embedded in handlers to share review plumbing.
type reviewer struct {
	review ReviewFunc
	policy ReviewPolicy
}

// SetReviewer enables interactive review for this handler.
func (r *reviewer) SetReviewer(fn ReviewFunc, policy ReviewPolicy) {
	r.review = fn
	r.policy = policy
}

func (r *reviewer) reviewing() bool { return r != nil && r.review != nil }

// shouldReview applies the review policy.
func (r *reviewer) shouldReview(res *splitter.SplitResult) bool {
	if !r.reviewing() {
		return false
	}
	if !r.policy.OnlyLowConfidence {
		return true
	}
	return hasLowConfidenceLLMItem(res.Categorizations, r.policy.ReviewThreshold)
}

func hasLowConfidenceLLMItem(cats []categorizer.ItemCategorization, threshold float64) bool {
	return categorizer.HasLowConfidenceLLM(cats, threshold)
}

// llmItemNames returns names of items whose categorization came from the LLM
// during this run (and was therefore just written to the cache).
func llmItemNames(cats []categorizer.ItemCategorization) []string {
	var names []string
	for _, c := range cats {
		if c.Source == categorizer.SourceLLM && c.ItemName != "" {
			names = append(names, c.ItemName)
		}
	}
	return names
}

// SortedTransactionIDs returns sorted unique non-empty transaction IDs.
func SortedTransactionIDs(txns ...*monarch.Transaction) []string {
	ids := make([]string, 0, len(txns))
	for _, t := range txns {
		if t == nil || t.ID == "" {
			continue
		}
		ids = append(ids, t.ID)
	}
	return NormalizeTransactionIDs(ids, nil)
}

// NormalizeTransactionIDs returns a canonical sorted unique slice of non-empty
// transaction IDs, falling back to tx.ID when ids has no non-empty entries.
func NormalizeTransactionIDs(ids []string, tx *monarch.Transaction) []string {
	out := make([]string, 0, len(ids)+1)
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	if len(out) == 0 && tx != nil && tx.ID != "" {
		out = append(out, tx.ID)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// gate shows the proposal to the reviewer. On approval it returns the result
// to apply (re-split from edited categorizations, no LLM call) and the review
// outcome. On skip/quit it returns skip != nil and the caller must return it
// without touching Monarch.
func (r *reviewer) gate(
	ctx context.Context,
	splitterImpl CategorySplitter,
	order providers.Order,
	tx *monarch.Transaction,
	txIDs []string,
	memberOrderIDs []string,
	res *splitter.SplitResult,
	cats []categorizer.Category,
	kind ReviewKind,
	consolidating bool,
	txCount int,
	dryRun bool,
) (final *splitter.SplitResult, outcome *ReviewOutcome, skip *ProcessResult, err error) {
	if !r.shouldReview(res) {
		return res, nil, nil, nil
	}
	threshold := r.policy.ReviewThreshold
	if threshold <= 0 {
		threshold = LowConfidenceThreshold
	}
	txIDs = NormalizeTransactionIDs(txIDs, tx)
	dec, err := r.review(ctx, ReviewRequest{
		Order:            order,
		Transaction:      tx,
		TransactionIDs:   slices.Clone(txIDs),
		MemberOrderIDs:   slices.Clone(memberOrderIDs),
		Result:           res,
		Categories:       cats,
		Kind:             kind,
		Consolidating:    consolidating,
		TransactionCount: txCount,
		DryRun:           dryRun,
		ReviewThreshold:  threshold,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("review: %w", err)
	}

	outcome = &ReviewOutcome{Action: dec.Action, LLMItems: llmItemNames(res.Categorizations)}
	switch dec.Action {
	case ReviewSkip, ReviewQuit:
		reason := SkipReasonUser
		if dec.Action == ReviewQuit {
			reason = SkipReasonQuit
		}
		return nil, outcome, &ProcessResult{Skipped: true, SkipReason: reason, Review: outcome, QuitRequested: dec.Action == ReviewQuit}, nil
	}

	final = res
	if len(dec.Categorizations) > 0 {
		if len(dec.Categorizations) != len(res.Categorizations) {
			return nil, nil, nil, fmt.Errorf("review returned %d categorizations, expected %d", len(dec.Categorizations), len(res.Categorizations))
		}
		normalized, overrides, edited, evict := applyReviewEdits(res.Categorizations, dec)
		outcome.Overrides = overrides
		outcome.EditedItems = edited
		outcome.EvictItems = evict
		if len(edited) > 0 {
			final, err = splitterImpl.BuildSplitResult(order, tx, res.Items, normalized)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("re-split after edit: %w", err)
			}
		}
	}
	outcome.SaveOverrides = len(outcome.Overrides) > 0
	return final, outcome, nil, nil
}

func applyReviewEdits(
	before []categorizer.ItemCategorization,
	dec ReviewDecision,
) (normalized []categorizer.ItemCategorization, overrides []ItemOverride, edited []string, evict []string) {
	normalized = append([]categorizer.ItemCategorization(nil), dec.Categorizations...)
	for i := range before {
		catChanged := before[i].CategoryID != normalized[i].CategoryID
		confirmedAsUser := before[i].Source != categorizer.SourceUser && normalized[i].Source == categorizer.SourceUser
		if !catChanged && !confirmedAsUser {
			continue
		}
		name := normalized[i].ItemName
		if name == "" {
			name = before[i].ItemName
			normalized[i].ItemName = name
		}
		normalized[i].Source = categorizer.SourceUser
		normalized[i].Confidence = 1.0
		normalized[i].NeedsReview = false
		normalized[i].CacheSource = ""
		edited = append(edited, name)

		save := dec.SaveOverrides
		if dec.SaveByIndex != nil {
			save = dec.SaveByIndex[i]
		}
		if save {
			overrides = append(overrides, ItemOverride{
				ItemName:     name,
				CategoryID:   normalized[i].CategoryID,
				CategoryName: normalized[i].CategoryName,
			})
		} else {
			evict = append(evict, name)
		}
	}
	return normalized, overrides, edited, evict
}

// previewTransaction builds a stand-in for the transaction that consolidating
// txns would produce, so the review can show correct signs/amounts before any
// Monarch transaction is merged or deleted.
func previewTransaction(txns []*monarch.Transaction) *monarch.Transaction {
	if len(txns) == 1 {
		return txns[0]
	}
	preview := &monarch.Transaction{ID: "preview"}
	sum := 0.0
	for _, t := range txns {
		if t == nil {
			continue
		}
		if preview.ID == "preview" {
			preview.ID = t.ID
			preview.Date = t.Date
			preview.Category = t.Category
		}
		sum += t.Amount
	}
	preview.Amount = math.Round(sum*100) / 100
	return preview
}

// releaseTransactions frees transaction IDs claimed for an order that the user
// skipped, so another order can still match them in this run.
func releaseTransactions(used map[string]bool, txns ...*monarch.Transaction) {
	for _, t := range txns {
		if t != nil {
			delete(used, t.ID)
		}
	}
}

// reviewBeforeConsolidation previews and reviews an order whose Monarch charges
// would be merged. Nothing is consolidated or deleted unless the user approves.
// On skip/quit it releases every claimed transaction and returns the skip result.
func (r *reviewer) reviewBeforeConsolidation(
	ctx context.Context,
	splitterImpl CategorySplitter,
	order providers.Order,
	matched []*monarch.Transaction,
	preview *monarch.Transaction,
	used map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*approvedSplit, *ProcessResult, error) {
	if !r.reviewing() || len(matched) < 2 {
		return nil, nil, nil
	}
	if preview == nil {
		preview = previewTransaction(matched)
	}
	res, err := splitterImpl.SplitOrder(ctx, order, preview, catCategories, monarchCategories)
	if err != nil {
		return nil, nil, err
	}
	final, outcome, skip, err := r.gate(ctx, splitterImpl, order, preview, SortedTransactionIDs(matched...), nil, res, catCategories, ReviewKindOrder, true, len(matched), dryRun)
	if err != nil {
		return nil, nil, err
	}
	if skip != nil {
		releaseTransactions(used, matched...)
		return nil, skip, nil
	}
	return &approvedSplit{items: final.Items, categorizations: final.Categorizations, review: outcome}, nil, nil
}

// splitForApply returns the split result to write: either the categorizations
// approved before consolidation (re-split against the real consolidated
// transaction, no LLM call) or a fresh categorization reviewed in place.
// skip is non-nil when the user skipped/quit.
func (r *reviewer) splitForApply(
	ctx context.Context,
	splitterImpl CategorySplitter,
	order providers.Order,
	tx *monarch.Transaction,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	kind ReviewKind,
	dryRun bool,
) (res *splitter.SplitResult, outcome *ReviewOutcome, skip *ProcessResult, err error) {
	if approved := approvedFrom(ctx); approved != nil {
		res, err = splitterImpl.BuildSplitResult(order, tx, approved.items, approved.categorizations)
		return res, approved.review, nil, err
	}
	res, err = splitterImpl.SplitOrder(ctx, order, tx, catCategories, monarchCategories)
	if err != nil {
		return nil, nil, nil, err
	}
	return r.gateInPlace(ctx, splitterImpl, order, tx, res, catCategories, kind, dryRun)
}

func (r *reviewer) gateInPlace(
	ctx context.Context,
	splitterImpl CategorySplitter,
	order providers.Order,
	tx *monarch.Transaction,
	res *splitter.SplitResult,
	cats []categorizer.Category,
	kind ReviewKind,
	dryRun bool,
) (*splitter.SplitResult, *ReviewOutcome, *ProcessResult, error) {
	return r.gate(ctx, splitterImpl, order, tx, SortedTransactionIDs(tx), nil, res, cats, kind, false, 1, dryRun)
}

// IsUserSkip reports whether a result came from a user skip or quit.
func IsUserSkip(res *ProcessResult) bool {
	return res != nil && res.Skipped && res.Review != nil &&
		(strings.EqualFold(res.SkipReason, SkipReasonUser) || strings.EqualFold(res.SkipReason, SkipReasonQuit))
}

// reviewSkipError carries a user skip/quit up through helpers that return
// only an error (e.g. per-refund processing).
type reviewSkipError struct{ res *ProcessResult }

func (e *reviewSkipError) Error() string { return e.res.SkipReason }
