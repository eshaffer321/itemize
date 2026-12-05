package handlers

import (
	"context"
	"fmt"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// RichCategorySplitter is an optional extension of CategorySplitter that returns
// splits, single-category metadata, and per-item categorization provenance in
// a single stateless call.
type RichCategorySplitter interface {
	CategorySplitter
	SplitOrder(
		ctx context.Context,
		order providers.Order,
		transaction *monarch.Transaction,
		catCategories []categorizer.Category,
		monarchCategories []*monarch.TransactionCategory,
	) (*splitter.SplitResult, error)
}

type splitResultBuilder interface {
	BuildSplitResult(
		order providers.Order,
		transaction *monarch.Transaction,
		items []categorizer.Item,
		categorizations []categorizer.ItemCategorization,
	) (*splitter.SplitResult, error)
}

type orderLinkSetting interface {
	IncludeOrderLinks() bool
}

func buildSplitResult(
	catSplitter CategorySplitter,
	order providers.Order,
	transaction *monarch.Transaction,
	items []categorizer.Item,
	categorizations []categorizer.ItemCategorization,
) (*splitter.SplitResult, error) {
	if builder, ok := catSplitter.(splitResultBuilder); ok {
		return builder.BuildSplitResult(order, transaction, items, categorizations)
	}
	return splitter.BuildSplitResult(order, transaction, items, categorizations)
}

func includeOrderLinksEnabled(catSplitter CategorySplitter) bool {
	if setting, ok := catSplitter.(orderLinkSetting); ok {
		return setting.IncludeOrderLinks()
	}
	return true
}

func splitOrderWithDetails(
	ctx context.Context,
	catSplitter CategorySplitter,
	order providers.Order,
	transaction *monarch.Transaction,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
) (*splitter.SplitResult, error) {
	if rich, ok := catSplitter.(RichCategorySplitter); ok {
		return rich.SplitOrder(ctx, order, transaction, catCategories, monarchCategories)
	}

	splits, err := catSplitter.CreateSplits(ctx, order, transaction, catCategories, monarchCategories)
	if err != nil {
		return nil, fmt.Errorf("split creation error: %w", err)
	}

	orderItems := order.GetItems()
	items := make([]categorizer.Item, len(orderItems))
	for i, item := range orderItems {
		items[i] = categorizer.Item{
			Name:             item.GetName(),
			Price:            item.GetPrice(),
			Quantity:         int(item.GetQuantity()),
			RetailerCategory: item.GetCategory(),
			Provider:         order.GetProviderName(),
		}
	}

	out := &splitter.SplitResult{
		Splits: splits,
		Items:  items,
	}
	if splits == nil {
		categoryID, notes, err := catSplitter.GetSingleCategoryInfo(ctx, order, catCategories)
		if err != nil {
			return nil, fmt.Errorf("get category info error: %w", err)
		}
		out.CategoryID = categoryID
		out.Notes = notes
		out.CategoryName = extractCategoryNameFromNotes(notes)
	}
	return out, nil
}

func extractCategoryNameFromNotes(notes string) string {
	if idx := strings.Index(notes, ":"); idx > 0 {
		return strings.TrimSpace(notes[:idx])
	}
	return ""
}
