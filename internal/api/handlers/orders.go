package handlers

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	appcache "github.com/eshaffer321/itemize/internal/application/cache"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// OrdersHandler handles order-related HTTP requests.
type OrdersHandler struct {
	*Base
	cfg *config.Config
}

// NewOrdersHandler creates a new orders handler.
func NewOrdersHandler(repo storage.Repository, cfg *config.Config) *OrdersHandler {
	return &OrdersHandler{
		Base: NewBase(repo),
		cfg:  cfg,
	}
}

// List handles GET /api/orders - returns paginated list of orders.
func (h *OrdersHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid query string"))
		return
	}

	var runID int64
	if rawRunID := strings.TrimSpace(q.Get("run_id")); rawRunID != "" {
		parsed, parseErr := strconv.ParseInt(rawRunID, 10, 64)
		if parseErr != nil || parsed < 1 {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid run_id parameter: must be a positive integer"))
			return
		}
		runID = parsed
	}

	var needsReview *bool
	if rawNeedsReview := strings.TrimSpace(q.Get("needs_review")); rawNeedsReview != "" {
		parsed, parseErr := strconv.ParseBool(rawNeedsReview)
		if parseErr != nil {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid needs_review parameter: must be a boolean"))
			return
		}
		needsReview = &parsed
	}

	threshold := appcache.ResolveReviewThreshold(h.cfg)

	parseInt := func(name string, defaultVal int) int {
		if raw := q.Get(name); raw != "" {
			if v, parseErr := strconv.Atoi(raw); parseErr == nil {
				return v
			}
		}
		return defaultVal
	}
	parseBool := func(name string, defaultVal bool) bool {
		if raw := q.Get(name); raw != "" {
			if v, parseErr := strconv.ParseBool(raw); parseErr == nil {
				return v
			}
		}
		return defaultVal
	}

	// Parse query parameters
	filters := storage.OrderFilters{
		Provider:        q.Get("provider"),
		Status:          q.Get("status"),
		Search:          q.Get("search"),
		RunID:           runID,
		NeedsReview:     needsReview,
		ReviewThreshold: threshold,
		DaysBack:        parseInt("days_back", 0),
		Limit:           parseInt("limit", 50),
		Offset:          parseInt("offset", 0),
		OrderBy:         q.Get("order_by"),
		OrderDesc:       parseBool("order_desc", true),
	}
	if filters.Offset < 0 {
		filters.Offset = 0
	}

	// Query repository
	result, err := h.repo.ListOrders(filters)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	// Convert to response
	response := dto.OrderListResponse{
		Orders:     make([]dto.OrderResponse, 0, len(result.Orders)),
		TotalCount: result.TotalCount,
		Limit:      result.Limit,
		Offset:     result.Offset,
	}

	for _, order := range result.Orders {
		response.Orders = append(response.Orders, toOrderResponse(order, threshold))
	}

	h.WriteJSON(w, http.StatusOK, response)
}

// Get handles GET /api/orders/{id} - returns a single order by ID.
func (h *OrdersHandler) Get(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	orderID, ok := decodePathParam(r, "id")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid order ID encoding"))
		return
	}
	if orderID == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("order ID is required"))
		return
	}

	record, err := h.repo.GetRecord(orderID)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	if record == nil {
		h.WriteError(w, http.StatusNotFound, dto.NotFoundError("order"))
		return
	}

	txns, err := h.repo.GetOrderTransactions(orderID)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	attempts, err := h.repo.GetAttemptsByOrderID(orderID)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	threshold := appcache.ResolveReviewThreshold(h.cfg)
	response := dto.OrderDetailResponse{
		OrderResponse: toOrderResponse(record, threshold),
		Transactions:  make([]dto.OrderTransactionResponse, 0, len(txns)),
		Attempts:      make([]dto.OrderAttemptResponse, 0, len(attempts)),
	}
	for _, txn := range txns {
		response.Transactions = append(response.Transactions, toOrderTransactionResponse(txn))
	}
	for _, attempt := range attempts {
		response.Attempts = append(response.Attempts, toOrderAttemptResponse(attempt, threshold))
	}

	h.WriteJSON(w, http.StatusOK, response)
}

func toOrderResponse(record *storage.ProcessingRecord, threshold float64) dto.OrderResponse {
	response := dto.OrderResponse{
		OrderID:           record.OrderID,
		RunID:             record.RunID,
		Provider:          record.Provider,
		TransactionID:     record.TransactionID,
		OrderDate:         record.OrderDate.Format("2006-01-02"),
		ProcessedAt:       record.ProcessedAt.UTC().Format(time.RFC3339),
		OrderTotal:        record.OrderTotal,
		OrderSubtotal:     record.OrderSubtotal,
		OrderTax:          record.OrderTax,
		OrderTip:          record.OrderTip,
		TransactionAmount: record.TransactionAmount,
		Status:            record.Status,
		ErrorMessage:      httpsec.SanitizeDiagnosticText(record.ErrorMessage),
		ItemCount:         record.ItemCount,
		SplitCount:        record.SplitCount,
		DryRun:            record.DryRun,
		NeedsReview:       storage.RecordNeedsReview(record, threshold),
		CategoryID:        record.CategoryID,
		CategoryName:      record.CategoryName,
		MonarchNotes:      record.MonarchNotes,
		MultiDeliveryData: toMultiDeliveryResponse(record),
		OrderFees:         rawJSONOrNil(record.OrderFeesJSON),
		MatchDiagnostics:  rawJSONOrNil(record.MatchDiagnosticsJSON),
		Items:             make([]dto.ItemResponse, 0, len(record.Items)),
		Splits:            make([]dto.SplitResponse, 0, len(record.Splits)),
	}

	for _, item := range record.Items {
		response.Items = append(response.Items, toItemResponse(item))
	}

	for _, split := range record.Splits {
		splitResp := dto.SplitResponse{
			CategoryID:   split.CategoryID,
			CategoryName: split.CategoryName,
			Amount:       split.Amount,
			Notes:        split.Notes,
			Items:        make([]dto.ItemResponse, 0, len(split.Items)),
		}
		for _, item := range split.Items {
			splitResp.Items = append(splitResp.Items, toItemResponse(item))
		}
		response.Splits = append(response.Splits, splitResp)
	}

	return response
}

func toItemResponse(item storage.OrderItem) dto.ItemResponse {
	return dto.ItemResponse{
		Name:        item.Name,
		Quantity:    item.Quantity,
		UnitPrice:   item.UnitPrice,
		TotalPrice:  item.TotalPrice,
		SKU:         item.SKU,
		Category:    item.Category,
		CategoryID:  item.CategoryID,
		Source:      item.Source,
		Confidence:  item.Confidence,
		Unmapped:    item.Unmapped,
		NeedsReview: item.NeedsReview,
		CacheSource: item.CacheSource,
	}
}

func toMultiDeliveryResponse(record *storage.ProcessingRecord) *dto.MultiDeliveryResponse {
	trimmed := strings.TrimSpace(record.MultiDeliveryData)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	info, err := record.GetMultiDeliveryInfo()
	if err != nil || info == nil {
		return nil
	}
	return &dto.MultiDeliveryResponse{
		IsMultiDelivery:           info.IsMultiDelivery,
		ChargeCount:               info.ChargeCount,
		OriginalTransactionIDs:    slices.Clone(info.OriginalTransactionIDs),
		ChargeAmounts:             slices.Clone(info.ChargeAmounts),
		ConsolidatedTransactionID: info.ConsolidatedTransactionID,
		UnfinishedMerge:           info.UnfinishedMerge,
		UndeletedTransactionIDs:   slices.Clone(info.UndeletedTransactionIDs),
		UndeletedAmounts:          maps.Clone(info.UndeletedAmounts),
		MergedTotal:               info.MergedTotal,
	}
}

func rawJSONOrNil(raw string) json.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || !json.Valid([]byte(trimmed)) {
		return nil
	}
	return json.RawMessage(trimmed)
}

func toOrderTransactionResponse(txn storage.OrderTransaction) dto.OrderTransactionResponse {
	return dto.OrderTransactionResponse{
		ID:            txn.ID,
		RunID:         txn.RunID,
		OrderID:       txn.OrderID,
		TransactionID: txn.TransactionID,
		Role:          txn.Role,
		Amount:        txn.Amount,
		CategoryID:    txn.CategoryID,
		CategoryName:  txn.CategoryName,
		Notes:         txn.Notes,
		ObservedAt:    txn.ObservedAt,
		SupersededAt:  txn.SupersededAt,
	}
}

func toOrderAttemptResponse(attempt storage.ProcessingAttempt, threshold float64) dto.OrderAttemptResponse {
	return dto.OrderAttemptResponse{
		ID:            attempt.ID,
		RunID:         attempt.RunID,
		CreatedAt:     attempt.CreatedAt,
		OrderResponse: toOrderResponse(&attempt.ProcessingRecord, threshold),
	}
}
