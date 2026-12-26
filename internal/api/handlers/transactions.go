package handlers

import (
	"errors"
	"net/http"
	"time"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const (
	defaultTransactionLimit    = 50
	maxTransactionLimit        = 500
	defaultTransactionDaysBack = 30
	maxTransactionDaysBack     = 365
)

// TransactionsHandler handles transaction-related HTTP requests.
type TransactionsHandler struct {
	*Base
	monarchProvider MonarchProvider
}

// NewTransactionsHandler creates a new transactions handler.
func NewTransactionsHandler(monarchProvider MonarchProvider) *TransactionsHandler {
	return &TransactionsHandler{
		Base:            &Base{},
		monarchProvider: monarchProvider,
	}
}

// List handles GET /api/transactions - returns paginated list of transactions from Monarch.
func (h *TransactionsHandler) List(w http.ResponseWriter, r *http.Request) {
	mClient, ok := h.resolveMonarchClient(w, h.monarchProvider)
	if !ok {
		return
	}

	limit := ParseIntParam(r, "limit", defaultTransactionLimit)
	if limit <= 0 {
		limit = defaultTransactionLimit
	} else if limit > maxTransactionLimit {
		limit = maxTransactionLimit
	}

	offset := ParseIntParam(r, "offset", 0)
	if offset < 0 {
		offset = 0
	}

	daysBack := ParseIntParam(r, "days_back", defaultTransactionDaysBack)
	if daysBack <= 0 {
		daysBack = defaultTransactionDaysBack
	} else if daysBack > maxTransactionDaysBack {
		daysBack = maxTransactionDaysBack
	}

	search := r.URL.Query().Get("search")
	pendingOnly := ParseBoolParam(r, "pending", false)

	query := mClient.Transactions.Query()

	endDate := time.Now()
	startDate := endDate.AddDate(0, 0, -daysBack)
	query = query.Between(startDate, endDate)

	if search != "" {
		query = query.Search(search)
	}

	query = query.Limit(limit).Offset(offset)

	result, err := query.Execute(r.Context())
	if err != nil {
		if h.handleMonarchError(w, err, "failed to query Monarch transactions") {
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	transactions := result.Transactions
	if pendingOnly {
		filtered := make([]*monarch.Transaction, 0)
		for _, txn := range transactions {
			if txn.Pending {
				filtered = append(filtered, txn)
			}
		}
		transactions = filtered
	}

	response := dto.TransactionListResponse{
		Transactions: make([]dto.TransactionResponse, 0, len(transactions)),
		TotalCount:   result.TotalCount,
		Limit:        limit,
		Offset:       offset,
		HasMore:      result.HasMore,
	}

	for _, txn := range transactions {
		response.Transactions = append(response.Transactions, toTransactionResponse(txn))
	}

	h.WriteJSON(w, http.StatusOK, response)
}

// Get handles GET /api/transactions/{id} - returns a single transaction with details.
func (h *TransactionsHandler) Get(w http.ResponseWriter, r *http.Request) {
	transactionID, ok := decodePathParam(r, "id")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid transaction ID encoding"))
		return
	}
	if transactionID == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("transaction ID is required"))
		return
	}

	mClient, ok := h.resolveMonarchClient(w, h.monarchProvider)
	if !ok {
		return
	}

	details, err := mClient.Transactions.Get(r.Context(), transactionID)
	if err != nil {
		if errors.Is(err, monarch.ErrNotFound) {
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("transaction"))
			return
		}
		if h.handleMonarchError(w, err, "failed to fetch Monarch transaction") {
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	response := toTransactionDetailResponse(details)
	h.WriteJSON(w, http.StatusOK, response)
}

// toTransactionResponse converts a Monarch transaction to an API response.
func toTransactionResponse(txn *monarch.Transaction) dto.TransactionResponse {
	response := dto.TransactionResponse{
		ID:              txn.ID,
		Date:            txn.Date.Format("2006-01-02"),
		Amount:          txn.Amount,
		Pending:         txn.Pending,
		HideFromReports: txn.HideFromReports,
		PlaidName:       txn.PlaidName,
		Notes:           txn.Notes,
		HasSplits:       txn.HasSplits,
		IsRecurring:     txn.IsRecurring,
		NeedsReview:     txn.NeedsReview,
		CreatedAt:       txn.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:       txn.UpdatedAt.UTC().Format(time.RFC3339),
		Tags:            make([]dto.TagResponse, 0),
	}

	if txn.ReviewedAt != nil {
		response.ReviewedAt = txn.ReviewedAt.Format("2006-01-02")
	}

	if txn.Merchant != nil {
		response.Merchant = &dto.MerchantResponse{
			ID:   txn.Merchant.ID,
			Name: txn.Merchant.Name,
		}
	}

	if txn.Account != nil {
		response.Account = &dto.TransactionAccountResponse{
			ID:          txn.Account.ID,
			DisplayName: txn.Account.DisplayName,
			Mask:        txn.Account.Mask,
			LogoURL:     txn.Account.LogoURL,
		}
	}

	if txn.Category != nil {
		response.Category = toCategoryResponse(txn.Category)
	}

	for _, tag := range txn.Tags {
		if tag != nil {
			response.Tags = append(response.Tags, dto.TagResponse{
				ID:    tag.ID,
				Name:  tag.Name,
				Color: tag.Color,
			})
		}
	}

	return response
}

// toTransactionDetailResponse converts a Monarch transaction detail to an API response.
func toTransactionDetailResponse(details *monarch.TransactionDetails) dto.TransactionDetailResponse {
	base := toTransactionResponse(details.Transaction)

	response := dto.TransactionDetailResponse{
		TransactionResponse: base,
		OriginalMerchant:    details.OriginalMerchant,
		Splits:              make([]dto.TransactionSplitResponse, 0),
	}

	if details.OriginalCategory != nil {
		response.OriginalCategory = toCategoryResponse(details.OriginalCategory)
	}

	for _, split := range details.Splits {
		if split != nil {
			splitResp := dto.TransactionSplitResponse{
				ID:     split.ID,
				Amount: split.Amount,
				Notes:  split.Notes,
			}

			if split.Merchant != nil {
				splitResp.Merchant = &dto.MerchantResponse{
					ID:   split.Merchant.ID,
					Name: split.Merchant.Name,
				}
			}

			if split.Category != nil {
				splitResp.Category = toCategoryResponse(split.Category)
			}

			response.Splits = append(response.Splits, splitResp)
		}
	}

	return response
}

// toCategoryResponse converts a Monarch category to an API response.
func toCategoryResponse(cat *monarch.TransactionCategory) *dto.CategoryResponse {
	if cat == nil {
		return nil
	}

	response := &dto.CategoryResponse{
		ID:               cat.ID,
		Name:             cat.Name,
		Icon:             cat.Icon,
		IsSystemCategory: cat.IsSystemCategory,
	}

	if cat.Group != nil {
		response.Group = &dto.CategoryGroupResponse{
			ID:   cat.Group.ID,
			Name: cat.Group.Name,
			Type: cat.Group.Type,
		}
	}

	return response
}
