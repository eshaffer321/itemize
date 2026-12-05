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

// Splitter creates transaction splits from categorized orders
type Splitter struct {
	categorizer       Categorizer
	lastResult        *categorizer.CategorizationResult // Cache last categorization
	lastOrderID       string                            // Track which order was cached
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
		// Nothing categorized (e.g. no items): preserve legacy behavior.
		return out, nil
	}
	orderRef := resolveOrderFooter(order, opts)
	if groupCount == 1 {
		if hasUnassigned {
			out.CategoryID = ""
			out.CategoryName = ""
			out.Notes = appendOrderFooter(formatSingleCategoryNotes(order.GetItems(), "Unassigned"), orderRef)
			return out, nil
		}
		out.CategoryID = categorizations[0].CategoryID
		out.CategoryName = categorizations[0].CategoryName
		out.Notes = appendOrderFooter(formatSingleCategoryNotes(order.GetItems(), out.CategoryName), orderRef)
		return out, nil
	}
	if hasUnassigned {
		// Mixed mapped + unassigned items: never emit a Monarch split with an empty CategoryID.
		out.CategoryID = ""
		out.CategoryName = ""
		out.Notes = appendOrderFooter(formatGroupedNotes(order.GetItems(), categorizations), orderRef)
		return out, nil
	}

	splits, err := buildMultiCategorySplits(order, transaction, categorizations, opts)
	if err != nil {
		return nil, err
	}
	out.Splits = splits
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

func formatNoteItemLine(name string, quantity, price float64) string {
	clean := sanitizeNoteItemName(name)
	if quantity > 1 {
		return fmt.Sprintf("- %s (x%.0f) $%.2f", clean, quantity, price)
	}
	return fmt.Sprintf("- %s $%.2f", clean, price)
}

func formatSingleCategoryNotes(orderItems []providers.OrderItem, categoryName string) string {
	itemDetails := make([]string, 0, len(orderItems))
	for _, orderItem := range orderItems {
		itemDetails = append(itemDetails, formatNoteItemLine(orderItem.GetName(), orderItem.GetQuantity(), orderItem.GetPrice()))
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

func formatGroupedNotes(orderItems []providers.OrderItem, categorizations []categorizer.ItemCategorization) string {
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
		g.itemDetails = append(g.itemDetails, formatNoteItemLine(orderItem.GetName(), orderItem.GetQuantity(), orderItem.GetPrice()))
	}

	sections := make([]string, 0, len(groupOrder))
	for _, g := range groupOrder {
		sections = append(sections, formatCategoryGroupNotes(g.header, g.itemDetails))
	}
	return strings.Join(sections, "\n\n")
}

// CreateSplits creates transaction splits for a multi-category order
//
// Returns:
//   - nil, nil: Single category detected - caller should update transaction category instead
//   - splits, nil: Multiple categories - splits ready to apply
//   - nil, error: Error occurred during categorization or split creation
//
// For single-category orders, the caller should use Monarch's Update API to set
// the category and notes rather than creating splits.
func (s *Splitter) CreateSplits(
	ctx context.Context,
	order providers.Order,
	transaction *monarch.Transaction,
	categories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
) ([]*monarch.TransactionSplit, error) {
	// Convert items for categorization
	items := toCategorizerItems(order)

	// Get categories from AI (or use cache if same order)
	var result *categorizer.CategorizationResult
	if s.lastOrderID == order.GetID() && s.lastResult != nil {
		// Use cached result
		result = s.lastResult
	} else {
		// Fetch new categorization
		var err error
		result, err = s.categorizer.CategorizeItems(ctx, items, categories)
		if err != nil {
			return nil, err
		}
		// Cache the result
		s.lastResult = result
		s.lastOrderID = order.GetID()
	}

	// Group items by category to detect single vs multi-category.
	// Cap at len(items): if the LLM returned extra entries (hallucination), only
	// the first N entries map to real items, and those are all that matter.
	groupCount, hasUnassigned := classifyCategoryGroups(len(items), result.Categorizations)

	// If only one category (or any unassigned items), return nil so caller updates
	// transaction notes/review state instead of creating invalid Monarch splits.
	if groupCount <= 1 || hasUnassigned {
		return nil, nil
	}

	// Multiple categories - create splits
	return buildMultiCategorySplits(order, transaction, result.Categorizations, s.buildOptions())
}

// buildMultiCategorySplits creates splits for orders with multiple categories.
// Splits are emitted in order of each category's first appearance among the
// items so output is deterministic.
func buildMultiCategorySplits(
	order providers.Order,
	transaction *monarch.Transaction,
	categorizations []categorizer.ItemCategorization,
	opts BuildOptions,
) ([]*monarch.TransactionSplit, error) {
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

	// Calculate tax proportion
	subtotal := order.GetSubtotal()
	tax := order.GetTax()
	taxRate := 0.0
	if subtotal != 0 {
		taxRate = tax / subtotal
	}

	// Create splits for each category
	orderRef := resolveOrderFooter(order, opts)
	var splits []*monarch.TransactionSplit
	for _, group := range groupOrder {
		// Add proportional tax
		categoryTax := group.subtotal * taxRate
		categoryTotal := group.subtotal + categoryTax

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
			itemDetails = append(itemDetails, formatNoteItemLine(item.Name, float64(item.Quantity), item.Price))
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

	return splits, nil
}

// roundTo2 rounds a float64 to 2 decimal places
func roundTo2(x float64) float64 {
	return math.Round(x*100) / 100
}

// GetSingleCategoryInfo extracts category and notes for single-category orders
// This should only be called after CreateSplits returns nil (indicating single category)
// It uses the cached categorization result from CreateSplits to avoid duplicate AI calls
func (s *Splitter) GetSingleCategoryInfo(
	ctx context.Context,
	order providers.Order,
	categories []categorizer.Category,
) (categoryID string, notes string, err error) {
	// Use cached result if available (should be from CreateSplits call)
	var result *categorizer.CategorizationResult
	if s.lastOrderID == order.GetID() && s.lastResult != nil {
		result = s.lastResult
	} else {
		// Fallback: categorize if not cached (shouldn't happen in normal flow)
		items := toCategorizerItems(order)
		result, err = s.categorizer.CategorizeItems(ctx, items, categories)
		if err != nil {
			return "", "", err
		}
	}

	if len(result.Categorizations) == 0 {
		return "", "", fmt.Errorf("no categorizations returned")
	}

	orderItems := order.GetItems()
	orderRef := resolveOrderFooter(order, s.buildOptions())
	groupCount, hasUnassigned := classifyCategoryGroups(len(orderItems), result.Categorizations)
	if groupCount > 1 {
		return "", appendOrderFooter(formatGroupedNotes(orderItems, result.Categorizations), orderRef), nil
	}
	if hasUnassigned {
		return "", appendOrderFooter(formatSingleCategoryNotes(orderItems, "Unassigned"), orderRef), nil
	}

	// Get the single category ID (all items should have same category)
	categoryID = result.Categorizations[0].CategoryID
	categoryName := result.Categorizations[0].CategoryName

	// Build item details for notes with prices
	notes = appendOrderFooter(formatSingleCategoryNotes(orderItems, categoryName), orderRef)

	return categoryID, notes, nil
}
