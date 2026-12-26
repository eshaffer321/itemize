package splitter

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// Categorizer interface for dependency injection
type Categorizer interface {
	CategorizeItems(ctx context.Context, items []categorizer.Item, categories []categorizer.Category) (*categorizer.CategorizationResult, error)
}

// BuildOptions configures optional formatting behavior when building Monarch
// transaction notes and splits.
type BuildOptions struct {
	IncludeOrderLinks bool
}

// Splitter creates transaction splits from categorized orders. It holds no
// per-order state, so one Splitter is safely shared across handlers.
type Splitter struct {
	categorizer       Categorizer
	includeOrderLinks bool
}

// NewSplitter creates a new splitter
func NewSplitter(cat Categorizer) *Splitter {
	return &Splitter{
		categorizer:       cat,
		includeOrderLinks: true,
	}
}

// SetIncludeOrderLinks configures whether generated Monarch transaction and
// split notes append the provider's order URL or receipt reference footer.
func (s *Splitter) SetIncludeOrderLinks(enabled bool) {
	if s != nil {
		s.includeOrderLinks = enabled
	}
}

// IncludeOrderLinks reports whether order link/reference footers are enabled.
func (s *Splitter) IncludeOrderLinks() bool {
	if s == nil {
		return true
	}
	return s.includeOrderLinks
}

func (s *Splitter) buildOptions() BuildOptions {
	return BuildOptions{
		IncludeOrderLinks: s.IncludeOrderLinks(),
	}
}

// toCategorizerItems converts provider order items into categorizer items,
// preserving retailer category hints and provider name for rules and prompts.
func toCategorizerItems(order providers.Order) []categorizer.Item {
	orderItems := order.GetItems()
	providerName := order.GetProviderName()
	items := make([]categorizer.Item, len(orderItems))
	for i, orderItem := range orderItems {
		items[i] = categorizer.Item{
			Name:             orderItem.GetName(),
			Price:            orderItem.GetPrice(),
			Quantity:         int(orderItem.GetQuantity()),
			SKU:              strings.TrimSpace(orderItem.GetSKU()),
			RetailerCategory: orderItem.GetCategory(),
			Provider:         providerName,
		}
	}
	return items
}

// SplitResult holds the complete categorization and Monarch split output for
// an order in a single stateless call.
type SplitResult struct {
	Splits          []*monarch.TransactionSplit
	CategoryID      string
	CategoryName    string
	Notes           string
	Items           []categorizer.Item
	Categorizations []categorizer.ItemCategorization
}

// SplitOrder categorizes order items once and returns either multi-category
// Monarch splits or single-category metadata, alongside per-item provenance.
func (s *Splitter) SplitOrder(
	ctx context.Context,
	order providers.Order,
	transaction *monarch.Transaction,
	categories []categorizer.Category,
	_ []*monarch.TransactionCategory,
) (*SplitResult, error) {
	items := toCategorizerItems(order)

	result, err := s.categorizer.CategorizeItems(ctx, items, categories)
	if err != nil {
		return nil, err
	}

	return s.BuildSplitResult(order, transaction, items, result.Categorizations)
}

// BuildSplitResult builds splits or single-category notes using this splitter's
// formatting options.
func (s *Splitter) BuildSplitResult(
	order providers.Order,
	transaction *monarch.Transaction,
	items []categorizer.Item,
	categorizations []categorizer.ItemCategorization,
) (*SplitResult, error) {
	return BuildSplitResultWithOptions(order, transaction, items, categorizations, s.buildOptions())
}

// BuildSplitResult is the pure half of SplitOrder: given per-item
// categorizations (from the categorizer or edited by the user) it returns
// either multi-category Monarch splits with proportional tax or single-category
// metadata. It never calls the categorizer, so edits can be re-split without
// another LLM round trip.
func BuildSplitResult(
	order providers.Order,
	transaction *monarch.Transaction,
	items []categorizer.Item,
	categorizations []categorizer.ItemCategorization,
) (*SplitResult, error) {
	return BuildSplitResultWithOptions(order, transaction, items, categorizations, BuildOptions{IncludeOrderLinks: true})
}

// BuildSplitResultWithOptions is like BuildSplitResult but accepts explicit
// formatting options such as whether to append retailer order link footers.
func BuildSplitResultWithOptions(
	order providers.Order,
	transaction *monarch.Transaction,
	items []categorizer.Item,
	categorizations []categorizer.ItemCategorization,
	opts BuildOptions,
) (*SplitResult, error) {
	groupCount, hasUnassigned := classifyCategoryGroups(len(items), categorizations)

	out := &SplitResult{
		Items:           items,
		Categorizations: append([]categorizer.ItemCategorization(nil), categorizations...),
	}

	if groupCount == 0 {
		// Nothing categorized (e.g. no items): no splits and no category.
		return out, nil
	}
	var orderItems []providers.OrderItem
	if order != nil {
		orderItems = order.GetItems()
	}
	hasPricedItems := hasAnyPricedItem(orderItems, categorizations)
	omitPrices := !hasPricedItems && order != nil && order.GetTotal() != 0
	orderRef := resolveOrderFooter(order, opts)
	if groupCount == 1 {
		if hasUnassigned {
			out.CategoryID = ""
			out.CategoryName = ""
			out.Notes = appendOrderFooter(formatSingleCategoryNotes(orderItems, "Unassigned", omitPrices), orderRef)
			return out, nil
		}
		out.CategoryID = categorizations[0].CategoryID
		out.CategoryName = categorizations[0].CategoryName
		out.Notes = appendOrderFooter(formatSingleCategoryNotes(orderItems, out.CategoryName, omitPrices), orderRef)
		return out, nil
	}
	if hasUnassigned || !hasPricedItems {
		// Mixed mapped + unassigned items or unpriced multi-category items:
		// never emit a Monarch split with an empty CategoryID or fabricated zero-price shares.
		out.CategoryID = ""
		out.CategoryName = ""
		out.Notes = appendOrderFooter(formatGroupedNotes(orderItems, categorizations, omitPrices), orderRef)
		return out, nil
	}

	out.Splits = buildMultiCategorySplits(order, transaction, categorizations, opts)
	return out, nil
}

func classifyCategoryGroups(itemCount int, categorizations []categorizer.ItemCategorization) (groupCount int, hasUnassigned bool) {
	categoryGroups := make(map[string]bool)
	for i, cat := range categorizations {
		if i >= itemCount {
			break
		}
		id := strings.TrimSpace(cat.CategoryID)
		categoryGroups[id] = true
		if id == "" {
			hasUnassigned = true
		}
	}
	return len(categoryGroups), hasUnassigned
}

func sanitizeNoteItemName(name string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(name))
}

func resolveOrderFooter(order providers.Order, opts BuildOptions) string {
	if !opts.IncludeOrderLinks || order == nil {
		return ""
	}
	return sanitizeNoteItemName(providers.OrderReference(order))
}

func appendOrderFooter(notes, orderRef string) string {
	if notes == "" || orderRef == "" {
		return notes
	}
	return notes + "\n\n" + orderRef
}

// ExtractSingleCategoryHeader returns the category header ("Groceries:" -> "Groceries")
// when notes describe a single category section (ignoring any order reference footer).
// Multi-section grouped notes (mixed unassigned or unpriced multi-category) return ""
// so callers never mislabel a multi-category transaction with the first group's header.
func ExtractSingleCategoryHeader(notes string) string {
	sections := strings.Split(notes, "\n\n")
	var header string
	sectionCount := 0
	for _, section := range sections {
		firstLine, rest, hasNewline := strings.Cut(section, "\n")
		if !hasNewline || !strings.HasPrefix(rest, "- ") {
			continue
		}
		if idx := strings.Index(firstLine, ":"); idx > 0 {
			name := strings.TrimSpace(firstLine[:idx])
			if name != "" {
				sectionCount++
				if sectionCount > 1 {
					return ""
				}
				header = name
			}
		}
	}
	if sectionCount == 1 {
		return header
	}
	if len(sections) == 1 {
		if idx := strings.Index(notes, ":"); idx > 0 {
			return strings.TrimSpace(notes[:idx])
		}
	}
	return ""
}

func hasAnyPricedItem(orderItems []providers.OrderItem, categorizations []categorizer.ItemCategorization) bool {
	limit := min(len(orderItems), len(categorizations))
	for i := 0; i < limit; i++ {
		if orderItems[i].GetPrice() != 0 {
			return true
		}
	}
	return false
}

func formatNoteItemLine(name string, quantity, price float64, omitPrice bool) string {
	clean := sanitizeNoteItemName(name)
	qty := ""
	if quantity > 1 {
		qty = fmt.Sprintf(" (x%.0f)", quantity)
	}
	if omitPrice {
		return fmt.Sprintf("- %s%s", clean, qty)
	}
	return fmt.Sprintf("- %s%s $%.2f", clean, qty, price)
}

func formatSingleCategoryNotes(orderItems []providers.OrderItem, categoryName string, omitPrices bool) string {
	itemDetails := make([]string, 0, len(orderItems))
	for _, orderItem := range orderItems {
		itemDetails = append(itemDetails, formatNoteItemLine(orderItem.GetName(), orderItem.GetQuantity(), orderItem.GetPrice(), omitPrices))
	}
	return fmt.Sprintf("%s:\n%s", categoryName, strings.Join(itemDetails, "\n"))
}

func formatCategoryGroupNotes(categoryName string, itemDetails []string) string {
	noteContent := strings.Join(itemDetails, "\n")
	if len(itemDetails) > 3 {
		return fmt.Sprintf("%s: (%d items)\n%s", categoryName, len(itemDetails), noteContent)
	}
	return fmt.Sprintf("%s:\n%s", categoryName, noteContent)
}

func formatGroupedNotes(orderItems []providers.OrderItem, categorizations []categorizer.ItemCategorization, omitPrices bool) string {
	type noteGroup struct {
		header      string
		itemDetails []string
	}
	groups := make(map[string]*noteGroup)
	var groupOrder []*noteGroup

	for i, cat := range categorizations {
		if i >= len(orderItems) {
			break
		}
		id := strings.TrimSpace(cat.CategoryID)
		g := groups[id]
		if g == nil {
			header := strings.TrimSpace(cat.CategoryName)
			if id == "" || header == "" {
				header = "Unassigned"
			}
			g = &noteGroup{header: header}
			groups[id] = g
			groupOrder = append(groupOrder, g)
		}
		orderItem := orderItems[i]
		g.itemDetails = append(g.itemDetails, formatNoteItemLine(orderItem.GetName(), orderItem.GetQuantity(), orderItem.GetPrice(), omitPrices))
	}

	sections := make([]string, 0, len(groupOrder))
	for _, g := range groupOrder {
		sections = append(sections, formatCategoryGroupNotes(g.header, g.itemDetails))
	}
	return strings.Join(sections, "\n\n")
}

// buildMultiCategorySplits creates splits for orders with multiple categories.
// Splits are emitted in order of each category's first appearance among the
// items so output is deterministic.
func buildMultiCategorySplits(
	order providers.Order,
	transaction *monarch.Transaction,
	categorizations []categorizer.ItemCategorization,
	opts BuildOptions,
) []*monarch.TransactionSplit {
	// Group items by category
	type categoryGroup struct {
		categoryID   string
		categoryName string
		items        []categorizer.Item
		subtotal     float64
	}

	groups := make(map[string]*categoryGroup)
	var groupOrder []*categoryGroup

	// Map categorizations back to items
	orderItems := order.GetItems()
	for i, cat := range categorizations {
		if i >= len(orderItems) {
			break
		}

		item := categorizer.Item{
			Name:     orderItems[i].GetName(),
			Price:    orderItems[i].GetPrice(),
			Quantity: int(orderItems[i].GetQuantity()),
		}

		if groups[cat.CategoryID] == nil {
			g := &categoryGroup{
				categoryID:   cat.CategoryID,
				categoryName: cat.CategoryName,
				items:        []categorizer.Item{},
				subtotal:     0.0,
			}
			groups[cat.CategoryID] = g
			groupOrder = append(groupOrder, g)
		}

		groups[cat.CategoryID].items = append(groups[cat.CategoryID].items, item)
		groups[cat.CategoryID].subtotal += item.Price
	}

	const roundingTolerance = 0.01 + 1e-9

	itemsTotal := 0.0
	for _, group := range groupOrder {
		itemsTotal += group.subtotal
	}

	// Distribute tax, tip, and fees proportionally alongside item subtotals.
	base := order.GetSubtotal()
	if base == 0 {
		base = itemsTotal
	}
	extras := order.GetTax() + order.GetTip() + order.GetFees()
	extrasRate := 0.0
	if base != 0 {
		extrasRate = extras / base
	}

	// Scale proportionally when transaction.Amount differs from items + tax + tip + fees
	// beyond cent rounding (e.g., partial gift cards), keeping largestIdx strictly for rounding.
	expectedTotal := itemsTotal + itemsTotal*extrasRate
	scale := 1.0
	if absExpected := math.Abs(expectedTotal); absExpected > 0 {
		targetTotal := math.Abs(transaction.Amount)
		if math.Abs(targetTotal-absExpected) > roundingTolerance {
			scale = targetTotal / absExpected
		}
	}

	// Create splits for each category
	orderRef := resolveOrderFooter(order, opts)
	var splits []*monarch.TransactionSplit
	for _, group := range groupOrder {
		categoryTotal := (group.subtotal + group.subtotal*extrasRate) * scale

		// Match sign to transaction amount (negative for purchases, positive for returns)
		// The transaction.Amount already has the correct sign from Monarch
		// We just need to match our splits to that convention
		if transaction.Amount < 0 {
			// Purchase - splits should be negative
			categoryTotal = -math.Abs(categoryTotal)
		} else {
			// Return/refund - splits should be positive
			categoryTotal = math.Abs(categoryTotal)
		}

		// Round to 2 decimal places immediately
		// Monarch API rounds each split before validating, so we must pre-round
		// to ensure our sum calculation matches what Monarch will compute
		categoryTotal = roundTo2(categoryTotal)

		// Build item details for notes with prices
		itemDetails := make([]string, 0, len(group.items))
		for _, item := range group.items {
			itemDetails = append(itemDetails, formatNoteItemLine(item.Name, float64(item.Quantity), item.Price, false))
		}

		// Create split with detailed notes (newline-delimited)
		notes := appendOrderFooter(formatCategoryGroupNotes(group.categoryName, itemDetails), orderRef)

		split := &monarch.TransactionSplit{
			Amount:     categoryTotal,
			CategoryID: group.categoryID,
			Notes:      notes,
		}

		splits = append(splits, split)
	}

	// Adjust for rounding to ensure splits sum exactly to transaction amount
	// Since each split is already rounded to 2 decimals, the sum may differ
	// from the transaction amount by a few cents due to accumulated rounding
	if len(splits) > 0 {
		totalSplits := 0.0
		for _, split := range splits {
			totalSplits += split.Amount
		}

		// Round the sum to avoid floating point precision issues
		totalSplits = roundTo2(totalSplits)
		diff := roundTo2(transaction.Amount - totalSplits)

		if diff != 0 {
			// Add difference to largest split to balance
			largestIdx := 0
			largestAmount := 0.0
			for i, split := range splits {
				if math.Abs(split.Amount) > largestAmount {
					largestAmount = math.Abs(split.Amount)
					largestIdx = i
				}
			}
			splits[largestIdx].Amount = roundTo2(splits[largestIdx].Amount + diff)
		}
	}

	return splits
}

// roundTo2 rounds a float64 to 2 decimal places
func roundTo2(x float64) float64 {
	return math.Round(x*100) / 100
}
