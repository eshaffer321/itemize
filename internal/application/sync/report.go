package sync

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// LowConfidenceThreshold marks LLM categorizations below this confidence score
// for inline callout in CLI output.
const LowConfidenceThreshold = categorizer.LowConfidenceThreshold

// EffectiveReviewThreshold returns threshold when valid in (0, 1], falling back
// to LowConfidenceThreshold.
func EffectiveReviewThreshold(threshold float64) float64 {
	return categorizer.ResolveReviewThreshold(&threshold, nil)
}

// ItemNeedsReview reports whether a categorized item report requires human
// review under threshold, delegating to categorizer.IsLowConfidenceSignals so
// report formatting, CLI callouts, and Monarch NeedsReview flagging share one
// provenance/confidence predicate. ItemReport does not carry CategoryID (which
// lives on the enclosing SplitReport); empty-category checks happen upstream
// when the categorization is built (producing SourceNone / NeedsReview=true).
func ItemNeedsReview(item ItemReport, threshold float64) bool {
	return categorizer.IsLowConfidenceSignals(
		item.Source,
		item.CacheSource,
		item.Confidence,
		item.ConfidenceUnknown,
		item.NeedsReview,
		threshold,
	)
}

// OrderOutcome describes the disposition of a single order or refund during a sync run.
type OrderOutcome string

const (
	OutcomeProcessed        OrderOutcome = "processed"
	OutcomeReconciled       OrderOutcome = "reconciled"
	OutcomeRefund           OrderOutcome = "refund"
	OutcomeRefundGroup      OrderOutcome = "refund_group"
	OutcomePending          OrderOutcome = "pending"
	OutcomeUnmatched        OrderOutcome = "unmatched"
	OutcomeSkippedProcessed OrderOutcome = "skipped_processed"
	OutcomeSkipped          OrderOutcome = "skipped"
	OutcomeSkippedByUser    OrderOutcome = "skipped_by_user"
	OutcomeError            OrderOutcome = "error"
)

// FetchSummary summarizes initial provider and Monarch fetches once complete.
type FetchSummary struct {
	OrdersFetched      int
	TransactionsCount  int
	TotalCategories    int
	EligibleCategories int
	Owner              string
}

// SourceCounts tracks how many items were resolved by rules, cache, user edit, LLM, or left unassigned.
type SourceCounts struct {
	Rules         int `json:"rules"`
	Cache         int `json:"cache"`
	User          int `json:"user"`
	LLM           int `json:"llm"`
	Unassigned    int `json:"unassigned"`
	LowConfidence int `json:"low_confidence"`
}

// FormattedItemReport is the JSON wire representation of one categorized item
// shared by CLI JSON output and HTTP API responses.
type FormattedItemReport struct {
	Name              string  `json:"name"`
	Price             float64 `json:"price"`
	Quantity          int     `json:"quantity"`
	Source            string  `json:"source,omitempty"`
	CacheSource       string  `json:"cache_source,omitempty"`
	Confidence        float64 `json:"confidence,omitempty"`
	ConfidenceUnknown bool    `json:"confidence_unknown,omitempty"`
	NeedsReview       bool    `json:"needs_review"`
}

// FormattedSplitReport is the JSON wire representation of one category
// allocation within a sync order report.
type FormattedSplitReport struct {
	CategoryID   string                `json:"category_id,omitempty"`
	CategoryName string                `json:"category_name"`
	Amount       float64               `json:"amount"`
	Items        []FormattedItemReport `json:"items"`
}

// FormattedOrderReport is the JSON wire representation of an OrderReport shared
// by CLI JSON output and HTTP API responses.
type FormattedOrderReport struct {
	OrderID                 string                 `json:"order_id"`
	OrderDate               string                 `json:"order_date,omitempty"`
	OrderTotal              float64                `json:"order_total"`
	Outcome                 string                 `json:"outcome"`
	Reason                  string                 `json:"reason,omitempty"`
	TransactionID           string                 `json:"transaction_id,omitempty"`
	TransactionAmount       float64                `json:"transaction_amount,omitempty"`
	MatchedTransactionCount int                    `json:"matched_transaction_count,omitempty"`
	Splits                  []FormattedSplitReport `json:"splits"`
	Refunds                 []FormattedOrderReport `json:"refunds,omitempty"`
	GroupSize               int                    `json:"group_size,omitempty"`
	GroupItems              []string               `json:"group_items,omitempty"`
}

// FormatOrderReport converts an OrderReport into its shared JSON wire struct,
// computing per-item needs_review with ItemNeedsReview and applying an optional
// formatReason transform (e.g., diagnostic sanitization on HTTP endpoints).
func FormatOrderReport(r OrderReport, defaultThreshold float64, formatReason func(string) string) FormattedOrderReport {
	threshold := EffectiveReviewThreshold(r.ReviewThreshold)
	if r.ReviewThreshold <= 0 {
		threshold = EffectiveReviewThreshold(defaultThreshold)
	}

	splits := make([]FormattedSplitReport, 0, len(r.Splits))
	for _, sp := range r.Splits {
		items := make([]FormattedItemReport, 0, len(sp.Items))
		for _, it := range sp.Items {
			items = append(items, FormattedItemReport{
				Name:              it.Name,
				Price:             it.Price,
				Quantity:          it.Quantity,
				Source:            it.Source,
				CacheSource:       it.CacheSource,
				Confidence:        it.Confidence,
				ConfidenceUnknown: it.ConfidenceUnknown,
				NeedsReview:       ItemNeedsReview(it, threshold),
			})
		}
		splits = append(splits, FormattedSplitReport{
			CategoryID:   sp.CategoryID,
			CategoryName: sp.CategoryName,
			Amount:       sp.Amount,
			Items:        items,
		})
	}

	var refunds []FormattedOrderReport
	if len(r.Refunds) > 0 {
		refunds = make([]FormattedOrderReport, 0, len(r.Refunds))
		for _, rf := range r.Refunds {
			refunds = append(refunds, FormatOrderReport(rf, threshold, formatReason))
		}
	}

	var groupItems []string
	if len(r.GroupItems) > 0 {
		groupItems = slices.Clone(r.GroupItems)
	}

	orderDate := ""
	if !r.OrderDate.IsZero() {
		orderDate = r.OrderDate.Format("2006-01-02")
	}

	reason := r.Reason
	if formatReason != nil {
		reason = formatReason(reason)
	}

	return FormattedOrderReport{
		OrderID:                 r.OrderID,
		OrderDate:               orderDate,
		OrderTotal:              r.OrderTotal,
		Outcome:                 string(r.Outcome),
		Reason:                  reason,
		TransactionID:           r.TransactionID,
		TransactionAmount:       r.TransactionAmount,
		MatchedTransactionCount: r.MatchedTransactionCount,
		Splits:                  splits,
		Refunds:                 refunds,
		GroupSize:               r.GroupSize,
		GroupItems:              groupItems,
	}
}

// FormatOrderReports converts a slice of OrderReports into a non-nil slice of
// shared JSON wire structs.
func FormatOrderReports(reports []OrderReport, defaultThreshold float64, formatReason func(string) string) []FormattedOrderReport {
	out := make([]FormattedOrderReport, 0, len(reports))
	for _, r := range reports {
		out = append(out, FormatOrderReport(r, defaultThreshold, formatReason))
	}
	return out
}

// ItemReport captures one categorized item for CLI rendering.
type ItemReport struct {
	Name              string
	Price             float64
	Quantity          int
	Source            string
	CacheSource       string
	Confidence        float64
	ConfidenceUnknown bool
	NeedsReview       bool
}

// SplitReport captures one category allocation within an OrderReport.
type SplitReport struct {
	CategoryID   string
	CategoryName string
	Amount       float64
	Items        []ItemReport
}

// OrderReport is the structured summary of a processed, reconciled, skipped,
// pending, refunded, or errored order.
type OrderReport struct {
	OrderID                 string
	OrderDate               time.Time
	OrderTotal              float64
	Outcome                 OrderOutcome
	Reason                  string
	TransactionID           string
	TransactionAmount       float64
	MatchedTransactionCount int
	Splits                  []SplitReport
	Refunds                 []OrderReport
	GroupSize               int
	GroupItems              []string
	ReviewThreshold         float64
}

func categoryNameLookup(monarchCategories []*monarch.TransactionCategory) map[string]string {
	lookup := make(map[string]string, len(monarchCategories))
	for _, cat := range monarchCategories {
		if cat != nil && cat.ID != "" {
			lookup[cat.ID] = cat.Name
		}
	}
	return lookup
}

func resolveCategoryName(id, fallbackName, notes string, catNames map[string]string) string {
	if name := strings.TrimSpace(fallbackName); name != "" {
		return name
	}
	if id != "" {
		if name := strings.TrimSpace(catNames[id]); name != "" {
			return name
		}
	}
	if idx := strings.Index(notes, ":"); idx > 0 {
		if name := strings.TrimSpace(notes[:idx]); name != "" {
			return name
		}
	}
	return "(uncategorized)"
}

func resolveUnassignedOrNotesCategoryName(
	categoryID string,
	categoryName string,
	notes string,
	cats []categorizer.ItemCategorization,
	catNames map[string]string,
) string {
	if categoryID == "" && categoryName == "" && len(cats) > 0 {
		var hasAssigned, hasUnassigned bool
		for _, c := range cats {
			if c.CategoryID == "" {
				hasUnassigned = true
			} else {
				hasAssigned = true
			}
		}
		if hasAssigned && hasUnassigned {
			return "Mixed (unassigned items)"
		}
		if hasUnassigned {
			if resolved := resolveCategoryName(categoryID, categoryName, notes, catNames); resolved != "(uncategorized)" {
				return resolved
			}
			return "Unassigned"
		}
	}
	return resolveCategoryName(categoryID, categoryName, notes, catNames)
}

func buildOrderReportFromHandlerResult(
	order providers.Order,
	res *handlers.ProcessResult,
	handlerErr error,
	catNames map[string]string,
) OrderReport {
	return buildOrderReportAt(order, res, handlerErr, catNames, time.Now())
}

func buildOrderReportAt(
	order providers.Order,
	res *handlers.ProcessResult,
	handlerErr error,
	catNames map[string]string,
	now time.Time,
) OrderReport {
	report := OrderReport{
		OrderID:    order.GetID(),
		OrderDate:  order.GetDate(),
		OrderTotal: order.GetTotal(),
	}

	if handlerErr != nil {
		report.Outcome = OutcomeError
		report.Reason = handlerErr.Error()
		if res != nil && res.Processed {
			if res.Transaction != nil {
				report.TransactionID = res.Transaction.ID
				report.TransactionAmount = res.Transaction.Amount
				report.MatchedTransactionCount = res.MatchedTransactionCount
				if report.MatchedTransactionCount == 0 {
					report.MatchedTransactionCount = 1
				}
			}
			report.Splits = buildSplitReports(res.Splits, res.CategoryID, res.CategoryName, res.MonarchNotes, report.TransactionAmount, res.CategorizedItems, res.Categorizations, catNames)
			for _, refund := range res.Refunds {
				report.Refunds = append(report.Refunds, buildInlineRefundReport(order, refund, catNames))
			}
		}
		return report
	}
	if res == nil {
		report.Outcome = OutcomeSkipped
		report.Reason = "no handler result"
		return report
	}
	if res.Skipped {
		skipReason := strings.TrimSpace(res.SkipReason)
		switch {
		case skipReason == handlers.SkipReasonUser || skipReason == handlers.SkipReasonQuit:
			report.Outcome = OutcomeSkippedByUser
			report.Reason = skipReason
		case IsPermanentSkipReason(skipReason):
			report.Outcome = OutcomeSkipped
			report.Reason = skipReason
		case IsUnmatchedSkipReason(skipReason):
			age := OrderAgeDays(order.GetDate(), now)
			if IsOrderStale(order.GetDate(), now) {
				report.Outcome = OutcomeUnmatched
				report.Reason = fmt.Sprintf("%s (%dd old)", skipReason, age)
			} else {
				report.Outcome = OutcomePending
				report.Reason = formatFreshPendingReason(skipReason, age)
			}
		default:
			report.Outcome = OutcomeError
			report.Reason = skipReason
		}
		return report
	}

	// Already-split Monarch reconciliation (SimpleHandler): do not treat Splits == nil as single-category.
	if len(res.ReconciledTransactions) > 0 {
		report.Outcome = OutcomeReconciled
		report.Reason = res.MonarchNotes
		report.MatchedTransactionCount = len(res.ReconciledTransactions)
		if res.Transaction != nil {
			report.TransactionID = res.Transaction.ID
		}
		total := 0.0
		for _, tx := range res.ReconciledTransactions {
			if tx != nil {
				total += tx.Amount
			}
		}
		report.TransactionAmount = total
		return report
	}

	report.Outcome = OutcomeProcessed
	if order.GetTotal() < 0 {
		report.Outcome = OutcomeRefund // the provider reports returns as separate orders
	}
	if res.Transaction != nil {
		report.TransactionID = res.Transaction.ID
		report.TransactionAmount = res.Transaction.Amount
		report.MatchedTransactionCount = res.MatchedTransactionCount
		if report.MatchedTransactionCount == 0 {
			report.MatchedTransactionCount = 1
		}
	}

	// Detect refund-only order (where primary transaction is the first refund).
	isRefundOnly := len(res.Refunds) > 0 && res.Transaction != nil && res.Refunds[0].Transaction != nil &&
		res.Transaction.ID == res.Refunds[0].Transaction.ID
	if isRefundOnly {
		report.Outcome = OutcomeRefund
		report.Splits = buildSplitReports(res.Splits, res.CategoryID, res.CategoryName, res.MonarchNotes, report.TransactionAmount, res.CategorizedItems, res.Categorizations, catNames)
		// Additional refunds beyond the primary one attach as sibling refund reports.
		for _, extra := range res.Refunds[1:] {
			report.Refunds = append(report.Refunds, buildInlineRefundReport(order, extra, catNames))
		}
		return report
	}

	report.Splits = buildSplitReports(res.Splits, res.CategoryID, res.CategoryName, res.MonarchNotes, report.TransactionAmount, res.CategorizedItems, res.Categorizations, catNames)
	for _, refund := range res.Refunds {
		report.Refunds = append(report.Refunds, buildInlineRefundReport(order, refund, catNames))
	}
	return report
}

func formatFreshPendingReason(skipReason string, age int) string {
	switch {
	case skipReason == "no matching transaction found",
		skipReason == "no matching transaction found for ledger amount",
		strings.HasPrefix(skipReason, "could not find all transactions:"):
		if age > 0 {
			return fmt.Sprintf("awaiting Monarch transaction (%dd old)", age)
		}
		return "awaiting Monarch transaction"
	default:
		return skipReason
	}
}

func buildInlineRefundReport(order providers.Order, refund handlers.RefundProcessResult, catNames map[string]string) OrderReport {
	r := OrderReport{
		OrderID:    order.GetID(),
		OrderDate:  order.GetDate(),
		OrderTotal: refund.Amount,
		Outcome:    OutcomeRefund,
	}
	if refund.Transaction != nil {
		r.TransactionID = refund.Transaction.ID
		r.TransactionAmount = refund.Transaction.Amount
		r.MatchedTransactionCount = 1
	}
	r.Splits = buildSplitReports(refund.Splits, refund.CategoryID, refund.CategoryName, refund.MonarchNotes, r.TransactionAmount, refund.CategorizedItems, refund.Categorizations, catNames)
	return r
}

func buildReconciledRecordReport(
	order providers.Order,
	record *storage.ProcessingRecord,
	tx *monarch.Transaction,
	catNames map[string]string,
) OrderReport {
	report := OrderReport{
		OrderID:                 order.GetID(),
		OrderDate:               order.GetDate(),
		OrderTotal:              order.GetTotal(),
		Outcome:                 OutcomeReconciled,
		MatchedTransactionCount: 1,
	}
	if tx != nil {
		report.TransactionID = tx.ID
		report.TransactionAmount = tx.Amount
	} else if record != nil {
		report.TransactionID = record.TransactionID
		report.TransactionAmount = record.TransactionAmount
	}
	if record == nil {
		return report
	}

	if len(record.Splits) > 0 {
		splits := make([]SplitReport, 0, len(record.Splits))
		for _, s := range record.Splits {
			items := make([]ItemReport, 0, len(s.Items))
			for _, it := range s.Items {
				qty := int(math.Round(it.Quantity))
				if qty <= 0 {
					qty = 1
				}
				items = append(items, ItemReport{
					Name:     it.Name,
					Price:    it.TotalPrice,
					Quantity: qty,
				})
			}
			splits = append(splits, SplitReport{
				CategoryID:   s.CategoryID,
				CategoryName: resolveCategoryName(s.CategoryID, s.CategoryName, s.Notes, catNames),
				Amount:       s.Amount,
				Items:        items,
			})
		}
		sortSplitReports(splits)
		report.Splits = splits
		return report
	}

	if record.CategoryID != "" || record.CategoryName != "" {
		report.Splits = []SplitReport{{
			CategoryID:   record.CategoryID,
			CategoryName: resolveCategoryName(record.CategoryID, record.CategoryName, record.MonarchNotes, catNames),
			Amount:       report.TransactionAmount,
		}}
	}
	return report
}

func buildSplitReports(
	splits []*monarch.TransactionSplit,
	categoryID string,
	categoryName string,
	notes string,
	txAmount float64,
	items []categorizer.Item,
	cats []categorizer.ItemCategorization,
	catNames map[string]string,
) []SplitReport {
	itemsByCatID := make(map[string][]ItemReport)
	allItems := make([]ItemReport, 0, len(items))

	for i, item := range items {
		ir := ItemReport{
			Name:     item.Name,
			Price:    item.Price,
			Quantity: item.Quantity,
		}
		if ir.Quantity <= 0 {
			ir.Quantity = 1
		}
		catKey := categoryID
		if i < len(cats) {
			ir.Source = cats[i].Source
			ir.CacheSource = cats[i].CacheSource
			ir.Confidence = cats[i].Confidence
			ir.ConfidenceUnknown = cats[i].ConfidenceUnknown
			ir.NeedsReview = cats[i].NeedsReview
			catKey = cats[i].CategoryID
		}
		allItems = append(allItems, ir)
		itemsByCatID[catKey] = append(itemsByCatID[catKey], ir)
	}

	if len(splits) == 0 {
		if categoryID == "" && categoryName == "" && notes == "" && len(allItems) == 0 {
			return nil
		}
		resolvedName := resolveUnassignedOrNotesCategoryName(categoryID, categoryName, notes, cats, catNames)
		return []SplitReport{{
			CategoryID:   categoryID,
			CategoryName: resolvedName,
			Amount:       txAmount,
			Items:        allItems,
		}}
	}

	out := make([]SplitReport, 0, len(splits))
	for _, s := range splits {
		if s == nil {
			continue
		}
		catName := ""
		if s.Category != nil {
			catName = s.Category.Name
		}
		out = append(out, SplitReport{
			CategoryID:   s.CategoryID,
			CategoryName: resolveCategoryName(s.CategoryID, catName, s.Notes, catNames),
			Amount:       s.Amount,
			Items:        itemsByCatID[s.CategoryID],
		})
	}
	sortSplitReports(out)
	return out
}

func sortSplitReports(splits []SplitReport) {
	sort.SliceStable(splits, func(i, j int) bool {
		ai := math.Abs(splits[i].Amount)
		aj := math.Abs(splits[j].Amount)
		if math.Abs(ai-aj) > 0.001 {
			return ai > aj
		}
		return splits[i].CategoryName < splits[j].CategoryName
	})
}

func tallyReportSources(report OrderReport, counts *SourceCounts) {
	if counts == nil {
		return
	}
	threshold := EffectiveReviewThreshold(report.ReviewThreshold)
	for _, s := range report.Splits {
		for _, item := range s.Items {
			switch item.Source {
			case categorizer.SourceRule:
				counts.Rules++
			case categorizer.SourceCache:
				counts.Cache++
				if item.CacheSource == categorizer.SourceLLM && ItemNeedsReview(item, threshold) {
					counts.LowConfidence++
				}
			case categorizer.SourceUser:
				counts.User++
			case categorizer.SourceLLM:
				counts.LLM++
				if ItemNeedsReview(item, threshold) {
					counts.LowConfidence++
				}
			case categorizer.SourceNone:
				counts.Unassigned++
			}
		}
	}
	for _, r := range report.Refunds {
		if r.ReviewThreshold <= 0 {
			r.ReviewThreshold = threshold
		}
		tallyReportSources(r, counts)
	}
}

func (o *Orchestrator) recordOrderReport(result *Result, opts Options, report OrderReport) {
	if report.ReviewThreshold <= 0 {
		report.ReviewThreshold = o.reviewThreshold()
	}
	for i := range report.Refunds {
		if report.Refunds[i].ReviewThreshold <= 0 {
			report.Refunds[i].ReviewThreshold = report.ReviewThreshold
		}
	}
	if result != nil {
		result.OrderReports = append(result.OrderReports, report)
		tallyReportSources(report, &result.Sources)
		switch report.Outcome {
		case OutcomePending:
			result.PendingCount++
		case OutcomeUnmatched:
			result.UnmatchedCount++
		}
	}
	if opts.OrderCallback != nil {
		opts.OrderCallback(report)
	}
}
