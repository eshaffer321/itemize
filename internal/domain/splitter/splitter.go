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

// Splitter creates transaction splits from categorized orders
type Splitter struct {
	categorizer Categorizer
	lastResult  *categorizer.CategorizationResult // Cache last categorization
	lastOrderID string                            // Track which order was cached
}

// NewSplitter creates a new splitter
func NewSplitter(cat Categorizer) *Splitter {
	return &Splitter{
		categorizer: cat,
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

	return BuildSplitResult(order, transaction, items, result.Categorizations)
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
	categoryGroups := make(map[string]bool)
	for i, cat := range categorizations {
		if i >= len(items) {
			break
		}
		categoryGroups[cat.CategoryID] = true
	}

	out := &SplitResult{
		Items:           items,
		Categorizations: append([]categorizer.ItemCategorization(nil), categorizations...),
	}

	if len(categoryGroups) == 1 {
		out.CategoryID = categorizations[0].CategoryID
		out.CategoryName = categorizations[0].CategoryName
		out.Notes = formatSingleCategoryNotes(order.GetItems(), out.CategoryName)
		return out, nil
	}
	if len(categoryGroups) == 0 {
		// Nothing categorized (e.g. no items): preserve legacy behavior.
		return out, nil
	}

	splits, err := buildMultiCategorySplits(order, transaction, categorizations)
	if err != nil {
		return nil, err
	}
	out.Splits = splits
	return out, nil
}

func sanitizeNoteItemName(name string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(name))
}

func formatSingleCategoryNotes(orderItems []providers.OrderItem, categoryName string) string {
	itemDetails := make([]string, 0, len(orderItems))
	for _, orderItem := range orderItems {
		name := sanitizeNoteItemName(orderItem.GetName())
		if orderItem.GetQuantity() > 1 {
			itemDetails = append(itemDetails, fmt.Sprintf("- %s (x%.0f) $%.2f", name, orderItem.GetQuantity(), orderItem.GetPrice()))
		} else {
			itemDetails = append(itemDetails, fmt.Sprintf("- %s $%.2f", name, orderItem.GetPrice()))
		}
	}
	return fmt.Sprintf("%s:\n%s", categoryName, strings.Join(itemDetails, "\n"))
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
	categoryGroups := make(map[string]bool)
	for i, cat := range result.Categorizations {
		if i >= len(items) {
			break
		}
		categoryGroups[cat.CategoryID] = true
	}

	// If only one category, return nil (caller should update transaction instead)
	if len(categoryGroups) == 1 {
		return nil, nil
	}

	// Multiple categories - create splits
	return buildMultiCategorySplits(order, transaction, result.Categorizations)
}

// buildMultiCategorySplits creates splits for orders with multiple categories.
// Splits are emitted in order of each category's first appearance among the
// items so output is deterministic.
func buildMultiCategorySplits(
	order providers.Order,
	transaction *monarch.Transaction,
	categorizations []categorizer.ItemCategorization,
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
		itemDetails := []string{}
		for _, item := range group.items {
			name := sanitizeNoteItemName(item.Name)
			if item.Quantity > 1 {
				itemDetails = append(itemDetails, fmt.Sprintf("- %s (x%d) $%.2f", name, item.Quantity, item.Price))
			} else {
				itemDetails = append(itemDetails, fmt.Sprintf("- %s $%.2f", name, item.Price))
			}
		}

		// Create split with detailed notes (newline-delimited)
		noteContent := strings.Join(itemDetails, "\n")
		var notes string
		if len(group.items) > 3 {
			notes = fmt.Sprintf("%s: (%d items)\n%s", group.categoryName, len(group.items), noteContent)
		} else {
			notes = fmt.Sprintf("%s:\n%s", group.categoryName, noteContent)
		}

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

	// Get the single category ID (all items should have same category)
	categoryID = result.Categorizations[0].CategoryID
	categoryName := result.Categorizations[0].CategoryName

	// Build item details for notes with prices
	notes = formatSingleCategoryNotes(order.GetItems(), categoryName)

	return categoryID, notes, nil
}
