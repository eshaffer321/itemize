package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/owners"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// ErrMonarchAuth aliases clients.ErrMonarchAuth for callers in sync and cli.
var ErrMonarchAuth = clients.ErrMonarchAuth

// IsMonarchAuthError reports whether err is a Monarch session/cookie auth failure.
func IsMonarchAuthError(err error) bool {
	return clients.IsMonarchAuthError(err)
}

// Data fetching functions for the sync orchestrator.
// These handle retrieving orders, transactions, and categories from external sources.

// fetchOrders fetches orders from the provider based on the given options
func (o *Orchestrator) fetchOrders(ctx context.Context, opts Options) ([]providers.Order, error) {
	if opts.OrderID != "" {
		started := time.Now()
		order, err := o.provider.GetOrderDetails(ctx, opts.OrderID)
		orders := make([]providers.Order, 0, 1)
		if order != nil {
			orders = append(orders, order)
		}
		var response any
		if o.storage != nil {
			response = summarizeOrdersForFetchLog(orders)
		}
		o.logProviderFetch("order_details", map[string]any{
			"order_id": opts.OrderID,
		}, response, err, time.Since(started), len(orders), 0)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch order %s: %w", opts.OrderID, err)
		}
		return orders, nil
	}

	endDate := time.Now()
	startDate := endDate.AddDate(0, 0, -opts.LookbackDays)

	o.logger.Debug("Fetching orders",
		"start_date", startDate.Format("2006-01-02"),
		"end_date", endDate.Format("2006-01-02"),
	)

	fetchOpts := providers.FetchOptions{
		StartDate:      startDate,
		EndDate:        endDate,
		MaxOrders:      opts.MaxOrders,
		IncludeDetails: true,
	}
	started := time.Now()
	orders, err := o.provider.FetchOrders(ctx, fetchOpts)
	var response any
	if o.storage != nil {
		response = summarizeOrdersForFetchLog(orders)
	}
	o.logProviderFetch("orders", map[string]any{
		"start_date":      startDate.Format("2006-01-02"),
		"end_date":        endDate.Format("2006-01-02"),
		"max_orders":      opts.MaxOrders,
		"include_details": true,
	}, response, err, time.Since(started), len(orders), 0)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch orders: %w", err)
	}

	o.logger.Debug("Fetched orders", "count", len(orders))

	return orders, nil
}

// monarchPageSize is the page size for Monarch transaction queries.
const monarchPageSize = 500

// maxMonarchPages bounds pagination so a misbehaving API cannot loop forever
// (100 pages = 50,000 transactions, far beyond any lookback window).
const maxMonarchPages = 100

// queryAllMonarchTransactions fetches every transaction in [start, end],
// following offset pagination. A single capped page silently drops the oldest
// charges on busy accounts, leaving their orders unmatched.
func (o *Orchestrator) queryAllMonarchTransactions(ctx context.Context, start, end time.Time) ([]*monarch.Transaction, error) {
	var all []*monarch.Transaction
	seen := make(map[string]bool)
	for page := 0; page < maxMonarchPages; page++ {
		list, err := o.clients.Monarch.Transactions.Query().
			Between(start, end).
			Limit(monarchPageSize).
			Offset(page * monarchPageSize).
			Execute(ctx)
		if err != nil {
			return nil, err
		}
		// Offsets can shift if a transaction posts mid-fetch, repeating a row
		// at the page boundary; keep each transaction once.
		for _, tx := range list.Transactions {
			if tx == nil || seen[tx.ID] {
				continue
			}
			seen[tx.ID] = true
			all = append(all, tx)
		}
		if !list.HasMore || len(list.Transactions) == 0 {
			return all, nil
		}
	}
	o.logger.Warn("Monarch transaction pagination limit reached; older transactions may be missing",
		"pages", maxMonarchPages, "fetched", len(all))
	return all, nil
}

// monarchBufferDays extends the transaction window before the order window, for
// date matching.
const monarchBufferDays = 7

// fetchMonarchTransactions fetches and filters transactions from Monarch
func (o *Orchestrator) fetchMonarchTransactions(ctx context.Context, opts Options) ([]*monarch.Transaction, error) {
	o.logger.Debug("Fetching Monarch transactions")

	endDate := time.Now()
	startDate := endDate.AddDate(0, 0, -opts.LookbackDays)

	request := map[string]any{
		"start_date": startDate.AddDate(0, 0, -monarchBufferDays).Format("2006-01-02"),
		"end_date":   endDate.Format("2006-01-02"),
		"page_size":  monarchPageSize,
	}
	started := time.Now()
	allTransactions, err := o.queryAllMonarchTransactions(ctx, startDate.AddDate(0, 0, -monarchBufferDays), endDate)
	if err != nil {
		o.logProviderFetch("monarch_transactions", request, nil, err, time.Since(started), 0, 0)
		return nil, clients.WrapMonarchError("fetch Monarch transactions", err)
	}
	txList := &monarch.TransactionList{Transactions: allTransactions}

	// Filter for provider transactions (excluding splits)
	var providerTransactions []*monarch.Transaction
	providerName := strings.ToLower(o.provider.DisplayName())
	for _, tx := range txList.Transactions {
		// Skip split transactions - only process parent transactions
		if tx.IsSplitTransaction {
			continue
		}
		if tx.Merchant != nil && strings.Contains(strings.ToLower(tx.Merchant.Name), providerName) {
			providerTransactions = append(providerTransactions, tx)
		}
	}

	o.logger.Debug("Fetched transactions",
		"total", len(txList.Transactions),
		"provider_transactions", len(providerTransactions),
	)
	o.logProviderFetch("monarch_transactions", request, map[string]any{
		"total_count":           len(txList.Transactions),
		"provider_count":        len(providerTransactions),
		"provider_transactions": summarizeTransactionsForFetchLog(providerTransactions),
	}, nil, time.Since(started), 0, len(providerTransactions))

	return providerTransactions, nil
}

// fetchCategories fetches categories from Monarch and converts to categorizer format,
// filtering out disabled categories, non-expense groups (income/transfer), and
// user-excluded categories.
func (o *Orchestrator) fetchCategories(ctx context.Context) ([]categorizer.Category, []*monarch.TransactionCategory, error) {
	o.logger.Debug("Loading Monarch categories")

	started := time.Now()
	categories, err := o.clients.Monarch.Transactions.Categories().List(ctx)
	o.logProviderFetch("monarch_categories", map[string]any{}, map[string]any{
		"category_count": len(categories),
	}, err, time.Since(started), 0, 0)
	if err != nil {
		return nil, nil, clients.WrapMonarchError("load Monarch categories", err)
	}

	catCategories := FilterMonarchCategories(categories, o.clients.ExcludeCategories)
	o.logger.Debug("Loaded categories",
		"total", len(categories),
		"eligible", len(catCategories),
		"filtered", len(categories)-len(catCategories),
	)

	return catCategories, categories, nil
}

// resolveSyncTag resolves (or creates once per non-dry-run sync) the configured
// Monarch sync tag and propagates its ID to all handlers and reconciliation.
func (o *Orchestrator) resolveSyncTag(ctx context.Context, opts Options) error {
	tagName := ""
	tagColor := config.DefaultSyncTagColor
	if o.clients != nil {
		tagName = strings.TrimSpace(o.clients.SyncTag)
		if strings.TrimSpace(o.clients.SyncTagColor) != "" {
			tagColor = strings.TrimSpace(o.clients.SyncTagColor)
		}
		o.syncMeta.ReviewLowConfidence = o.clients.ReviewLowConfidence
	}

	if tagName == "" {
		o.syncMeta.SyncTagID = ""
		o.applySyncMetadataConfig()
		return nil
	}

	if opts.DryRun {
		o.logger.Debug("[DRY RUN] Skipping Monarch sync tag resolution", "sync_tag", tagName)
		o.syncMeta.SyncTagID = ""
		o.applySyncMetadataConfig()
		return nil
	}

	if o.tagClient == nil {
		o.syncMeta.SyncTagID = ""
		o.applySyncMetadataConfig()
		return nil
	}

	started := time.Now()
	tags, err := o.tagClient.ListTags(ctx)
	o.logProviderFetch("monarch_tags", map[string]any{"sync_tag": tagName}, map[string]any{
		"tag_count": len(tags),
	}, err, time.Since(started), 0, 0)
	if err != nil {
		return clients.WrapMonarchError("list Monarch tags", err)
	}

	if matched := findMonarchTagByName(tags, tagName); matched != nil {
		o.syncMeta.SyncTagID = matched.ID
		o.applySyncMetadataConfig()
		o.logger.Debug("Resolved Monarch sync tag", "tag_name", matched.Name, "tag_id", matched.ID)
		return nil
	}

	created, err := o.tagClient.CreateTag(ctx, tagName, tagColor)
	if err != nil {
		return fmt.Errorf("failed to create Monarch sync tag %q: %w", tagName, err)
	}
	if created == nil || strings.TrimSpace(created.ID) == "" {
		return fmt.Errorf("failed to create Monarch sync tag %q: empty tag ID returned", tagName)
	}

	o.syncMeta.SyncTagID = strings.TrimSpace(created.ID)
	o.applySyncMetadataConfig()
	o.logger.Info("Created Monarch sync tag", "tag_name", created.Name, "tag_id", o.syncMeta.SyncTagID)
	return nil
}

// resolveOwner resolves the optional configured Monarch transaction owner
// against the household (including during -dry-run so typos fail fast before
// writing) and propagates OwnerUserID to all handlers and reconciliation.
func (o *Orchestrator) resolveOwner(ctx context.Context, opts Options) (string, error) {
	trimmed := strings.TrimSpace(opts.Owner)
	if trimmed == "" {
		o.syncMeta.OwnerUserID = nil
		o.applySyncMetadataConfig()
		return "", nil
	}
	if strings.EqualFold(trimmed, owners.SharedOwnerValue) {
		shared := ""
		o.syncMeta.OwnerUserID = &shared
		o.applySyncMetadataConfig()
		o.logger.Debug("Resolved Monarch transaction owner", "owner", owners.SharedOwnerValue)
		return owners.SharedOwnerValue, nil
	}
	if o.householdClient == nil {
		return "", fmt.Errorf("failed to resolve Monarch owner %q: household service is not configured", trimmed)
	}

	started := time.Now()
	hh, err := o.householdClient.GetHousehold(ctx)
	userCount := 0
	if hh != nil {
		userCount = len(hh.Users)
	}
	o.logProviderFetch("monarch_household", map[string]any{"owner": trimmed}, map[string]any{
		"user_count": userCount,
	}, err, time.Since(started), 0, 0)
	if err != nil {
		return "", fmt.Errorf("failed to fetch Monarch household for owner %q: %w", trimmed, err)
	}

	resolved, err := owners.Resolve(trimmed, hh)
	if err != nil {
		return "", err
	}
	o.syncMeta.OwnerUserID = resolved.OwnerUserIDPtr()
	o.applySyncMetadataConfig()
	o.logger.Debug("Resolved Monarch transaction owner", "owner", resolved.Label, "user_id", resolved.UserID)
	return resolved.Label, nil
}

func findMonarchTagByName(tags []*monarch.Tag, target string) *monarch.Tag {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil
	}
	var ciMatch *monarch.Tag
	for _, t := range tags {
		if t == nil || strings.TrimSpace(t.ID) == "" {
			continue
		}
		name := strings.TrimSpace(t.Name)
		if name == target {
			return t
		}
		if ciMatch == nil && strings.EqualFold(name, target) {
			ciMatch = t
		}
	}
	return ciMatch
}

// FilterMonarchCategories filters Monarch categories down to active, non-excluded
// expense categories suitable for retail item categorization.
func FilterMonarchCategories(categories []*monarch.TransactionCategory, excluded []string) []categorizer.Category {
	return clients.EligibleCategories(categories, excluded)
}

type orderFetchSummary struct {
	ID           string  `json:"id"`
	Date         string  `json:"date"`
	Total        float64 `json:"total"`
	Subtotal     float64 `json:"subtotal"`
	Tax          float64 `json:"tax"`
	Tip          float64 `json:"tip"`
	FeeTotal     float64 `json:"fee_total"`
	ItemCount    int     `json:"item_count"`
	RawOrderJSON string  `json:"raw_order_json,omitempty"`
}

type transactionFetchSummary struct {
	ID                 string  `json:"id"`
	Date               string  `json:"date"`
	Amount             float64 `json:"amount"`
	MerchantName       string  `json:"merchant_name,omitempty"`
	PlaidName          string  `json:"plaid_name,omitempty"`
	Pending            bool    `json:"pending"`
	HasSplits          bool    `json:"has_splits"`
	IsSplitTransaction bool    `json:"is_split_transaction"`
}

func summarizeOrdersForFetchLog(orders []providers.Order) []orderFetchSummary {
	summaries := make([]orderFetchSummary, 0, len(orders))
	for _, order := range orders {
		summary := orderFetchSummary{
			ID:        order.GetID(),
			Date:      order.GetDate().Format("2006-01-02"),
			Total:     order.GetTotal(),
			Subtotal:  order.GetSubtotal(),
			Tax:       order.GetTax(),
			Tip:       order.GetTip(),
			FeeTotal:  order.GetFees(),
			ItemCount: len(order.GetItems()),
		}
		if raw := order.GetRawData(); raw != nil {
			if data, err := json.Marshal(raw); err == nil {
				summary.RawOrderJSON = string(data)
			}
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

func summarizeTransactionsForFetchLog(txns []*monarch.Transaction) []transactionFetchSummary {
	summaries := make([]transactionFetchSummary, 0, len(txns))
	for _, tx := range txns {
		summary := transactionFetchSummary{
			ID:                 tx.ID,
			Date:               tx.Date.Format("2006-01-02"),
			Amount:             tx.Amount,
			PlaidName:          tx.PlaidName,
			Pending:            tx.Pending,
			HasSplits:          tx.HasSplits,
			IsSplitTransaction: tx.IsSplitTransaction,
		}
		if tx.Merchant != nil {
			summary.MerchantName = tx.Merchant.Name
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

func (o *Orchestrator) logProviderFetch(fetchType string, request, response any, fetchErr error, duration time.Duration, orderCount, transactionCount int) {
	if o.storage == nil {
		return
	}
	requestJSON, _ := json.Marshal(request)
	responseJSON, _ := json.Marshal(response)
	errText := ""
	if fetchErr != nil {
		errText = fetchErr.Error()
	}
	if err := o.storage.LogProviderFetch(&storage.ProviderFetchLog{
		RunID:            o.runID,
		Provider:         o.provider.DisplayName(),
		FetchType:        fetchType,
		RequestJSON:      string(requestJSON),
		ResponseJSON:     string(responseJSON),
		Error:            errText,
		DurationMs:       duration.Milliseconds(),
		OrderCount:       orderCount,
		TransactionCount: transactionCount,
	}); err != nil {
		o.logger.Warn("Failed to log provider fetch", "fetch_type", fetchType, "error", err)
	}
}
