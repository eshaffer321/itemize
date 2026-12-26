package costco

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmretry"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// ErrNonCardReceipt indicates a receipt was paid entirely with known non-card tenders
// (e.g., Executive Rebate, Shop Card, Gift Card, Cash) and has no bank transaction to match.
var ErrNonCardReceipt = errors.New("receipt paid entirely with non-card tenders")

// ErrUnparseableReceiptDate indicates a receipt has neither a valid
// TransactionDate nor a valid TransactionDateTime and cannot be matched safely.
var ErrUnparseableReceiptDate = errors.New("receipt has unparseable date")

// ErrOnlineOrdersPaginationIncomplete indicates online-order pagination stopped
// before all reported records were fetched (safety page cap or duplicate page).
var ErrOnlineOrdersPaginationIncomplete = errors.New("costco online orders pagination incomplete")

const (
	defaultOnlinePageSize = 10
	defaultMaxOnlinePages = 50
)

// IsAuthError reports whether err indicates Costco authentication failed
// (expired/rejected token or missing credentials in costco-go).
func IsAuthError(err error) bool {
	return errors.Is(err, costcogo.ErrAuth)
}

type costcoClient interface {
	GetOnlineOrders(ctx context.Context, startDate, endDate string, pageNumber, pageSize int) (*costcogo.OnlineOrdersResponse, error)
	GetReceipts(ctx context.Context, startDate, endDate, documentType, documentSubType string) (*costcogo.ReceiptsWithCountsResponse, error)
	GetReceiptDetail(ctx context.Context, barcode, documentType string) (*costcogo.Receipt, error)
}

// Provider implements the OrderProvider interface for Costco
type Provider struct {
	client         costcoClient
	appCfg         *config.Config
	account        string
	newSDKClient   func(costcogo.Config) costcoClient
	logger         *slog.Logger
	rateLimit      time.Duration
	sleep          func(ctx context.Context, d time.Duration) error
	now            func() time.Time
	lastRequest    time.Time
	onlinePageSize int
	maxOnlinePages int
}

func defaultCostcoSDKClient(cfg costcogo.Config) costcoClient {
	return costcogo.NewClient(cfg)
}

// NewProvider creates a Costco provider bound to account ("" for legacy
// ~/.costco/, or a named account under ~/.costco/accounts/<account>/).
// Around each operation it acquires the account's cross-process token lease,
// reloads tokens.json and config.json under that lease, and passes an explicit
// costcogo.Config.ConfigDir so parallel runs across multiple Costco accounts
// read and persist refreshed tokens in complete isolation.
func NewProvider(appCfg *config.Config, account string, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		appCfg:       appCfg,
		account:      strings.TrimSpace(account),
		logger:       logger,
		newSDKClient: defaultCostcoSDKClient,
		rateLimit:    3 * time.Second, // Conservative rate limit for Costco
		sleep:        llmretry.SleepWithContext,
		now:          time.Now,
	}
}

func (p *Provider) waitRateLimit(ctx context.Context) error {
	if p.rateLimit <= 0 || p.lastRequest.IsZero() {
		return nil
	}
	now := p.now
	if now == nil {
		now = time.Now
	}
	sleep := p.sleep
	if sleep == nil {
		sleep = llmretry.SleepWithContext
	}
	if remaining := p.rateLimit - now().Sub(p.lastRequest); remaining > 0 {
		return sleep(ctx, remaining)
	}
	return nil
}

func (p *Provider) markRequestDone() {
	if p.rateLimit <= 0 {
		return
	}
	now := p.now
	if now == nil {
		now = time.Now
	}
	p.lastRequest = now()
}

func (p *Provider) openClient(operation string) (costcoClient, func(), error) {
	if p.client != nil {
		return p.client, func() {}, nil
	}
	configDir, err := connectadapter.CostcoDirForAccount(p.account)
	if err != nil {
		return nil, func() {}, err
	}
	tokenPath := filepath.Join(configDir, "tokens.json")
	configPath := filepath.Join(configDir, "config.json")

	lease, lockErr := connectadapter.AcquireCostcoTokenLeaseIfDirExists(tokenPath, p.account, operation)
	if lockErr != nil {
		return nil, func() {}, lockErr
	}

	tokens, err := connectadapter.LoadCostcoTokens(tokenPath, p.account)
	if err != nil {
		lease.Release()
		return nil, func() {}, err
	}
	if tokens == nil || (strings.TrimSpace(tokens.IDToken) == "" && strings.TrimSpace(tokens.RefreshToken) == "") {
		lease.Release()
		fixCmd := targets.FixCommand(targets.ProviderCostco, p.account, "")
		return nil, func() {}, fmt.Errorf("%w (%s); run '%s'", connectadapter.ErrCostcoTokenNotFound, tokenPath, fixCmd)
	}

	savedConfig, err := connectadapter.LoadCostcoConfig(configPath, p.account)
	if err != nil {
		lease.Release()
		return nil, func() {}, fmt.Errorf("failed to load Costco config: %w", err)
	}

	effectiveCfg := connectadapter.ResolveCostcoClientConfig(p.appCfg, p.account, configDir, savedConfig, p.logger)
	builder := p.newSDKClient
	if builder == nil {
		builder = defaultCostcoSDKClient
	}
	return builder(effectiveCfg), lease.Release, nil
}

func (p *Provider) log() *slog.Logger {
	if p != nil && p.logger != nil {
		return p.logger
	}
	return slog.Default()
}

// Name returns the provider identifier
func (p *Provider) Name() string {
	return "costco"
}

// DisplayName returns the human-readable name
func (p *Provider) DisplayName() string {
	return "Costco"
}

// FetchOrders fetches orders within the specified date range.
//
// Auth failures (from online orders, receipts, or receipt details) and context
// cancellations fail the whole fetch immediately. A non-fatal source or
// per-receipt detail failure is reported in FetchResult.PartialErrors next to
// any usable orders, so the run can still process them while exiting non-zero.
// Both sources failing, or every attempted receipt detail failing with no
// usable orders remaining, is a failed fetch so zero orders never hides an
// outage or expired login.
func (p *Provider) FetchOrders(ctx context.Context, opts providers.FetchOptions) (providers.FetchResult, error) {
	client, release, err := p.openClient("costco sync")
	if err != nil {
		return providers.FetchResult{}, err
	}
	defer release()

	p.logger.Info("fetching orders",
		slog.Time("start_date", opts.StartDate),
		slog.Time("end_date", opts.EndDate),
		slog.Int("max_orders", opts.MaxOrders),
	)

	var result providers.FetchResult

	onlineOrders, onlineErr := p.fetchOnlineOrders(ctx, client, opts)
	if onlineErr != nil {
		if IsAuthError(onlineErr) || errors.Is(onlineErr, context.Canceled) {
			return providers.FetchResult{}, onlineErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(onlineErr, ctxErr) {
				return providers.FetchResult{}, onlineErr
			}
			return providers.FetchResult{}, ctxErr
		}
		result.PartialErrors = append(result.PartialErrors, onlineErr)
	}
	if len(onlineOrders) > 0 {
		result.Orders = append(result.Orders, onlineOrders...)
	}

	receipts, receiptPartialErrs, receiptsErr := p.fetchReceipts(ctx, client, opts)
	if receiptsErr != nil {
		if IsAuthError(receiptsErr) {
			if onlineErr != nil {
				return providers.FetchResult{}, errors.Join(onlineErr, receiptsErr)
			}
			return providers.FetchResult{}, receiptsErr
		}
		if errors.Is(receiptsErr, context.Canceled) || errors.Is(receiptsErr, context.DeadlineExceeded) {
			return providers.FetchResult{}, receiptsErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(receiptsErr, ctxErr) {
				return providers.FetchResult{}, receiptsErr
			}
			return providers.FetchResult{}, ctxErr
		}
		result.PartialErrors = append(result.PartialErrors, receiptsErr)
	}
	if len(receiptPartialErrs) > 0 {
		result.PartialErrors = append(result.PartialErrors, receiptPartialErrs...)
	}
	if len(receipts) > 0 {
		result.Orders = append(result.Orders, receipts...)
	}

	if len(result.Orders) == 0 {
		if onlineErr != nil && receiptsErr != nil {
			return providers.FetchResult{}, errors.Join(onlineErr, receiptsErr)
		}
		if len(receiptPartialErrs) > 0 {
			if onlineErr == nil && receiptsErr == nil {
				return providers.FetchResult{}, fmt.Errorf("failed to fetch any Costco receipt details (%d failed): %w", len(receiptPartialErrs), errors.Join(receiptPartialErrs...))
			}
			return providers.FetchResult{}, errors.Join(result.PartialErrors...)
		}
	}

	// Apply max orders limit if specified
	if opts.MaxOrders > 0 && len(result.Orders) > opts.MaxOrders {
		result.Orders = result.Orders[:opts.MaxOrders]
	}

	p.logger.Info("fetched orders",
		slog.Int("total", len(result.Orders)),
		slog.Int("partial_errors", len(result.PartialErrors)),
	)

	return result, nil
}

func (p *Provider) fetchOnlineOrders(ctx context.Context, client costcoClient, opts providers.FetchOptions) ([]providers.Order, error) {
	startDate := opts.StartDate.Format("2006-01-02")
	endDate := opts.EndDate.Format("2006-01-02")

	pageSize := p.onlinePageSize
	if pageSize <= 0 {
		pageSize = defaultOnlinePageSize
	}
	if opts.MaxOrders > 0 && opts.MaxOrders < pageSize {
		pageSize = opts.MaxOrders
	}
	maxPages := p.maxOnlinePages
	if maxPages <= 0 {
		maxPages = defaultMaxOnlinePages
	}

	var orders []providers.Order
	seenOrderIDs := make(map[string]struct{})
	fetchedRecords := 0
	totalRecords := 0

	for page := 1; ; page++ {
		if page > 1 {
			if err := ctx.Err(); err != nil {
				return orders, fmt.Errorf("failed to get online orders (page %d): %w", page, err)
			}
		}
		if page > maxPages {
			return orders, fmt.Errorf("online orders pagination stopped after %d pages (%d/%d records fetched): %w",
				maxPages, fetchedRecords, totalRecords, ErrOnlineOrdersPaginationIncomplete)
		}

		if err := p.waitRateLimit(ctx); err != nil {
			return orders, fmt.Errorf("failed to get online orders (page %d): %w", page, err)
		}
		response, err := client.GetOnlineOrders(ctx, startDate, endDate, page, pageSize)
		p.markRequestDone()
		if err != nil {
			return orders, fmt.Errorf("failed to get online orders (page %d): %w", page, err)
		}
		if response == nil || len(response.BCOrders) == 0 {
			if page > 1 && totalRecords > 0 && fetchedRecords < totalRecords {
				p.log().Warn("Costco online orders returned empty page early",
					slog.Int("page", page),
					slog.Int("fetched_records", fetchedRecords),
					slog.Int("total_records", totalRecords),
				)
			}
			break
		}

		if response.TotalNumberOfRecords > 0 {
			totalRecords = response.TotalNumberOfRecords
		}

		pageDupes := 0
		for i := range response.BCOrders {
			onlineOrder := &response.BCOrders[i]
			orderNum := strings.TrimSpace(onlineOrder.OrderNumber)
			if orderNum != "" {
				if _, seen := seenOrderIDs[orderNum]; seen {
					pageDupes++
					continue
				}
				seenOrderIDs[orderNum] = struct{}{}
			}
			order := p.convertOnlineOrder(onlineOrder, opts.IncludeDetails)
			if order.date.IsZero() {
				p.log().Warn("skipping Costco online order with unparseable date",
					slog.String("order_id", order.id),
					slog.String("order_placed_date", onlineOrder.OrderPlacedDate),
					slog.Float64("order_total", onlineOrder.OrderTotal),
				)
				continue
			}
			orders = append(orders, order)
			if opts.MaxOrders > 0 && len(orders) >= opts.MaxOrders {
				return orders, nil
			}
		}

		if page > 1 && pageDupes == len(response.BCOrders) {
			p.log().Warn("Costco online orders returned duplicate page",
				slog.Int("page", page),
				slog.Int("page_records", len(response.BCOrders)),
				slog.Int("fetched_records", fetchedRecords),
				slog.Int("total_records", totalRecords),
			)
			return orders, fmt.Errorf("online orders pagination returned duplicate page %d (%d/%d records fetched): %w",
				page, fetchedRecords, totalRecords, ErrOnlineOrdersPaginationIncomplete)
		}

		fetchedRecords += len(response.BCOrders) - pageDupes
		if fetchedRecords >= totalRecords {
			break
		}
	}

	return orders, nil
}

func (p *Provider) fetchReceipts(ctx context.Context, client costcoClient, opts providers.FetchOptions) ([]providers.Order, []error, error) {
	startDate := opts.StartDate.Format("2006-01-02")
	endDate := opts.EndDate.Format("2006-01-02")

	// Fetch warehouse receipts
	if err := p.waitRateLimit(ctx); err != nil {
		return nil, nil, fmt.Errorf("failed to get receipts: %w", err)
	}
	response, err := client.GetReceipts(ctx, startDate, endDate, "all", "all")
	p.markRequestDone()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get receipts: %w", err)
	}

	var orders []providers.Order
	var partialErrors []error
	for i := range response.Receipts {
		receipt := &response.Receipts[i]
		targetReceipt := receipt
		hasDetails := false

		// If we need details, always fetch the full receipt (items from GetReceipts are just placeholders)
		if opts.IncludeDetails {
			// Determine the correct documentType based on the receipt
			documentType := "warehouse" // default
			if receipt.DocumentType == "FuelReceipts" {
				documentType = "fuel"
			}

			if err := p.waitRateLimit(ctx); err != nil {
				return nil, nil, fmt.Errorf("cancelled while fetching receipt details: %w", err)
			}
			fullReceipt, err := client.GetReceiptDetail(ctx, receipt.TransactionBarcode, documentType)
			p.markRequestDone()
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if errors.Is(err, ctxErr) {
						return nil, nil, fmt.Errorf("cancelled while fetching receipt details: %w", err)
					}
					return nil, nil, fmt.Errorf("cancelled while fetching receipt details: %w", ctxErr)
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || IsAuthError(err) {
					return nil, nil, fmt.Errorf("failed to get receipt details for %s: %w", receipt.TransactionBarcode, err)
				}
				// Orchestrator logs each PartialErrors entry once at Error.
				p.log().Warn("failed to get receipt details; continuing with remaining receipts",
					slog.String("barcode", receipt.TransactionBarcode),
					slog.String("documentType", receipt.DocumentType),
					slog.String("error", err.Error()),
				)
				partialErrors = append(partialErrors, fmt.Errorf("costco receipt %s: %w", receipt.TransactionBarcode, err))
				continue
			}
			if fullReceipt == nil {
				p.log().Warn("received empty receipt details; continuing with remaining receipts",
					slog.String("barcode", receipt.TransactionBarcode),
					slog.String("documentType", receipt.DocumentType),
				)
				partialErrors = append(partialErrors, fmt.Errorf("costco receipt %s: empty receipt detail", receipt.TransactionBarcode))
				continue
			}
			targetReceipt = fullReceipt
			hasDetails = true
		}

		order := p.convertReceipt(targetReceipt, hasDetails)
		if order.nonCardOnly {
			p.log().Info("skipping Costco receipt paid entirely with non-card tenders",
				slog.String("receipt_id", order.id),
				slog.Float64("receipt_total", targetReceipt.Total),
			)
			continue
		}
		if order.date.IsZero() {
			p.log().Warn("skipping Costco receipt with unparseable date",
				slog.String("receipt_id", order.id),
				slog.String("transaction_date", targetReceipt.TransactionDate),
				slog.String("transaction_date_time", targetReceipt.TransactionDateTime),
				slog.Float64("receipt_total", targetReceipt.Total),
			)
			continue
		}
		orders = append(orders, order)
	}

	return orders, partialErrors, nil
}

// GetOrderDetails fetches detailed information for a specific order
func (p *Provider) GetOrderDetails(ctx context.Context, orderID string) (providers.Order, error) {
	// Try to parse as online order first
	// For now, we'll need to determine if this is a receipt barcode or online order ID
	// This is a simplified implementation

	// Assume it's a receipt barcode if it looks like one
	if len(orderID) > 10 {
		client, release, err := p.openClient("costco order details")
		if err != nil {
			return nil, err
		}
		defer release()

		if err := p.waitRateLimit(ctx); err != nil {
			return nil, fmt.Errorf("failed to get receipt details: %w", err)
		}
		receipt, err := client.GetReceiptDetail(ctx, orderID, "warehouse")
		p.markRequestDone()
		if err != nil {
			return nil, fmt.Errorf("failed to get receipt details: %w", err)
		}
		if receipt == nil {
			return nil, fmt.Errorf("costco: receipt %s: empty receipt detail", orderID)
		}
		order := p.convertReceipt(receipt, true)
		if order.nonCardOnly {
			p.log().Info("skipping Costco receipt paid entirely with non-card tenders",
				slog.String("receipt_id", order.id),
				slog.Float64("receipt_total", receipt.Total),
			)
			return nil, fmt.Errorf("costco: receipt %s: %w", orderID, ErrNonCardReceipt)
		}
		if order.date.IsZero() {
			p.log().Warn("skipping Costco receipt with unparseable date",
				slog.String("receipt_id", order.id),
				slog.String("transaction_date", receipt.TransactionDate),
				slog.String("transaction_date_time", receipt.TransactionDateTime),
				slog.Float64("receipt_total", receipt.Total),
			)
			return nil, fmt.Errorf("costco: receipt %s: %w", orderID, ErrUnparseableReceiptDate)
		}
		return order, nil
	}

	// Otherwise treat as online order (would need to implement proper lookup)
	return nil, fmt.Errorf("online order detail lookup not yet implemented")
}

// HealthCheck verifies the provider is working
func (p *Provider) HealthCheck(ctx context.Context) error {
	client, release, err := p.openClient("costco doctor")
	if err != nil {
		return err
	}
	defer release()

	// Try to fetch a minimal amount of data to verify connection
	endDate := time.Now().Format("2006-01-02")
	startDate := time.Now().AddDate(0, 0, -1).Format("2006-01-02")

	if err := p.waitRateLimit(ctx); err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}
	_, err = client.GetOnlineOrders(ctx, startDate, endDate, 1, 1)
	p.markRequestDone()
	if err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}
	return nil
}

// convertOnlineOrder converts a Costco online order to a CostcoOrder.
func (p *Provider) convertOnlineOrder(order *costcogo.OnlineOrder, includeDetails bool) *CostcoOrder {
	if order == nil {
		return &CostcoOrder{
			providerName: "Costco",
			orderType:    "online",
		}
	}

	orderDate := parseOnlineOrderDate(order.OrderPlacedDate)

	var items []providers.OrderItem
	if includeDetails {
		for _, lineItem := range order.OrderLineItems {
			items = append(items, &CostcoOrderItem{
				name:     lineItem.ItemDescription,
				quantity: 1, // Costco doesn't provide quantity in the response
				sku:      lineItem.ItemNumber,
			})
		}
	}

	return &CostcoOrder{
		id:           order.OrderNumber,
		date:         orderDate,
		total:        order.OrderTotal,
		items:        items,
		providerName: "Costco",
		orderType:    "online",
		rawData:      order,
	}
}

var onlineOrderDateLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02",
}

func parseOnlineOrderDate(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}
	for _, layout := range onlineOrderDateLayouts {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// convertReceipt converts a Costco receipt to the generic Order interface
func (p *Provider) convertReceipt(receipt *costcogo.Receipt, hasDetails bool) *CostcoOrder {
	if receipt == nil {
		return &CostcoOrder{
			providerName: "Costco",
			orderType:    "receipt",
		}
	}

	receiptDate := parseReceiptDate(receipt.TransactionDate, receipt.TransactionDateTime)

	charge := receiptChargeTotal(receipt)
	if len(charge.unknownTenders) > 0 {
		msg := "unrecognized Costco receipt tender; using recognized card total"
		if charge.total == roundCurrency(receipt.Total) {
			msg = "unrecognized Costco receipt tender; falling back to full receipt total"
		}
		p.log().Warn(msg,
			slog.String("receipt_id", receipt.TransactionBarcode),
			slog.Float64("receipt_total", receipt.Total),
			slog.Float64("charge_total", charge.total),
			slog.Any("tenders", charge.unknownTenders),
		)
	}
	chargeTotal, allocationRatio := charge.total, charge.ratio

	var items []providers.OrderItem
	if hasDetails {
		netted, orphaned := costcogo.NetDiscounts(receipt.ItemArray)
		orphanRatio := 1.0
		if len(orphaned) > 0 {
			var nettedSum, orphanedSum float64
			for _, item := range netted {
				nettedSum += item.Amount
			}
			for _, disc := range orphaned {
				orphanedSum += disc.Amount
			}
			if nettedSum > 0 && receipt.SubTotal > 0 && receipt.SubTotal < nettedSum && math.Abs((nettedSum+orphanedSum)-receipt.SubTotal) <= 0.02 {
				orphanRatio = receipt.SubTotal / nettedSum
			}
			allocatedProportionally := orphanRatio != 1.0
			for _, disc := range orphaned {
				p.log().Warn("found orphaned discount with no matching parent item",
					"receipt_id", receipt.TransactionBarcode,
					"discount_item", disc.ItemNumber,
					"parent_item_ref", disc.GetParentItemNumber(),
					"french_desc", disc.FrenchItemDescription1,
					"department", disc.ItemDepartmentNumber,
					"discount_amount", disc.Amount,
					"allocated_proportionally", allocatedProportionally,
				)
			}
		}
		itemScale := allocationRatio * orphanRatio
		for _, item := range netted {
			itemAmount := roundCurrency(item.Amount * itemScale)
			unitPrice := item.ItemUnitPriceAmount
			if unitPrice != 0 {
				unitPrice = roundCurrency(unitPrice * itemScale)
			}

			items = append(items, &CostcoOrderItem{
				name:      item.ItemDescription01,
				price:     itemAmount,
				quantity:  float64(item.Unit),
				unitPrice: unitPrice,
				sku:       item.ItemNumber,
			})
		}
	}

	subtotal := roundCurrency(receipt.SubTotal * allocationRatio)
	tax := roundCurrency(chargeTotal - subtotal)

	return &CostcoOrder{
		id:           receipt.TransactionBarcode,
		date:         receiptDate,
		total:        chargeTotal,
		subtotal:     subtotal,
		tax:          tax,
		items:        items,
		providerName: "Costco",
		orderType:    "receipt",
		nonCardOnly:  charge.nonCardOnly,
		rawData:      receipt,
	}
}

// parseReceiptDate tries TransactionDate ("2006-01-02") then
// TransactionDateTime ("2006-01-02T15:04:05"), returning the zero time if
// neither parses so callers never fabricate a matchable date.
func parseReceiptDate(transactionDate, transactionDateTime string) time.Time {
	if t, err := time.Parse("2006-01-02", transactionDate); err == nil {
		return t
	}
	if t, err := time.Parse("2006-01-02T15:04:05", transactionDateTime); err == nil {
		return t
	}
	return time.Time{}
}

type tenderKind uint8

const (
	tenderUnknown tenderKind = iota
	tenderBankCard
	tenderNonCard
)

type receiptCharge struct {
	total          float64
	ratio          float64
	nonCardOnly    bool
	unknownTenders []string
}

func receiptChargeTotal(receipt *costcogo.Receipt) receiptCharge {
	if receipt == nil {
		return receiptCharge{}
	}

	total := roundCurrency(receipt.Total)
	if total == 0 || len(receipt.TenderArray) == 0 {
		return receiptCharge{total: total, ratio: 1.0}
	}

	cardTotal := 0.0
	hasKnownNonCard := false
	var unknownTenders []string

	for _, tender := range receipt.TenderArray {
		switch classifyTender(tender) {
		case tenderBankCard:
			cardTotal += tender.AmountTender
		case tenderNonCard:
			if tender.AmountTender > 0 {
				hasKnownNonCard = true
			}
		case tenderUnknown:
			if tender.AmountTender > 0 {
				unknownTenders = append(unknownTenders, formatTenderLabel(tender))
			}
		}
	}

	if roundCurrency(cardTotal) == 0 {
		if len(unknownTenders) > 0 {
			return receiptCharge{
				total:          total,
				ratio:          1.0,
				unknownTenders: unknownTenders,
			}
		}
		if hasKnownNonCard {
			return receiptCharge{
				total:       0,
				ratio:       0,
				nonCardOnly: true,
			}
		}
		return receiptCharge{total: total, ratio: 1.0}
	}

	if receipt.Total < 0 {
		cardTotal = -math.Abs(cardTotal)
	} else {
		cardTotal = math.Abs(cardTotal)
	}

	chargeTotal := roundCurrency(cardTotal)
	return receiptCharge{
		total:          chargeTotal,
		ratio:          math.Abs(chargeTotal / receipt.Total),
		unknownTenders: unknownTenders,
	}
}

func classifyTender(tender costcogo.Tender) tenderKind {
	description := strings.ToUpper(strings.TrimSpace(tender.TenderDescription))
	typeName := strings.ToUpper(strings.TrimSpace(tender.TenderTypeName))
	if description == "" && typeName == "" {
		return tenderUnknown
	}
	value := description + " " + typeName

	// Check known non-card terms before bank card terms so labels like
	// "VISA GIFT CARD" or "CITI VISA REWARD" classify as non-card.
	nonCardTerms := []string{"CASH", "CHANGE", "REBATE", "REWARD", "CHECK", "SHOP CARD", "GIFT CARD"}
	for _, term := range nonCardTerms {
		if strings.Contains(value, term) {
			return tenderNonCard
		}
	}

	cardTerms := []string{"VISA", "MASTERCARD", "DEBIT", "DISCOVER", "AMEX", "AMERICAN EXPRESS"}
	for _, term := range cardTerms {
		if strings.Contains(value, term) {
			return tenderBankCard
		}
	}
	if hasAbbreviatedCardLabel(description) || hasAbbreviatedCardLabel(typeName) {
		return tenderBankCard
	}
	return tenderUnknown
}

func hasAbbreviatedCardLabel(label string) bool {
	tokens := strings.FieldsFunc(strings.ToUpper(label), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "VI", "MC", "AX", "DS", "DB":
	default:
		return false
	}
	if len(tokens) == 1 {
		return true
	}
	switch tokens[1] {
	case "ACCT", "ACCOUNT", "CARD", "CREDIT":
		return true
	default:
		return isAllDigits(tokens[1])
	}
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func formatTenderLabel(tender costcogo.Tender) string {
	desc := strings.TrimSpace(tender.TenderDescription)
	typeName := strings.TrimSpace(tender.TenderTypeName)
	var label string
	switch {
	case desc != "" && typeName != "" && !strings.EqualFold(desc, typeName):
		label = fmt.Sprintf("%s (%s)", desc, typeName)
	case desc != "":
		label = desc
	case typeName != "":
		label = typeName
	default:
		label = "<empty>"
	}

	code := strings.TrimSpace(tender.TenderTypeCode)
	subCode := strings.TrimSpace(tender.TenderSubTypeCode)
	switch {
	case code != "" && subCode != "":
		return fmt.Sprintf("%s [code=%s/%s]", label, code, subCode)
	case code != "":
		return fmt.Sprintf("%s [code=%s]", label, code)
	case subCode != "":
		return fmt.Sprintf("%s [subtype=%s]", label, subCode)
	default:
		return label
	}
}

func roundCurrency(amount float64) float64 {
	return math.Round(amount*100) / 100
}

// CostcoOrder implements the Order interface for Costco
type CostcoOrder struct {
	id           string
	date         time.Time
	total        float64
	subtotal     float64
	tax          float64
	tip          float64
	fees         float64
	items        []providers.OrderItem
	providerName string
	orderType    string // "online" or "receipt"
	nonCardOnly  bool
	rawData      interface{}
}

func (o *CostcoOrder) GetID() string                   { return o.id }
func (o *CostcoOrder) GetDate() time.Time              { return o.date }
func (o *CostcoOrder) GetTotal() float64               { return o.total }
func (o *CostcoOrder) GetSubtotal() float64            { return o.subtotal }
func (o *CostcoOrder) GetTax() float64                 { return o.tax }
func (o *CostcoOrder) GetTip() float64                 { return o.tip }
func (o *CostcoOrder) GetFees() float64                { return o.fees }
func (o *CostcoOrder) GetItems() []providers.OrderItem { return o.items }
func (o *CostcoOrder) GetProviderName() string         { return o.providerName }
func (o *CostcoOrder) GetRawData() interface{}         { return o.rawData }

// GetOrderReference returns a human-readable Costco receipt or order reference.
func (o *CostcoOrder) GetOrderReference() string {
	if o == nil {
		return ""
	}
	id := strings.TrimSpace(o.id)
	if id == "" {
		return ""
	}
	if o.orderType == "receipt" {
		return fmt.Sprintf("Receipt #%s", id)
	}
	return fmt.Sprintf("Order #%s", id)
}

var _ providers.OrderReferenceProvider = (*CostcoOrder)(nil)

// CostcoOrderItem implements the OrderItem interface for Costco
type CostcoOrderItem struct {
	name      string
	price     float64
	quantity  float64
	unitPrice float64
	sku       string
	category  string
}

func (i *CostcoOrderItem) GetName() string       { return i.name }
func (i *CostcoOrderItem) GetPrice() float64     { return i.price }
func (i *CostcoOrderItem) GetQuantity() float64  { return i.quantity }
func (i *CostcoOrderItem) GetUnitPrice() float64 { return i.unitPrice }
func (i *CostcoOrderItem) GetSKU() string        { return i.sku }
func (i *CostcoOrderItem) GetCategory() string   { return i.category }
