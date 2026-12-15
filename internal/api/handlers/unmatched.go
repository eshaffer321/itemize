package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	appunmatched "github.com/eshaffer321/itemize/internal/application/unmatched"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const (
	maxUnmatchedRequestBytes = 64 << 10
	defaultAPIClearReason    = "cleared via API"
)

// UnmatchedHandler handles /api/unmatched queue endpoints.
type UnmatchedHandler struct {
	*Base
	now func() time.Time
}

// NewUnmatchedHandler creates an unmatched queue handler backed by repo.
func NewUnmatchedHandler(repo storage.Repository) *UnmatchedHandler {
	return &UnmatchedHandler{
		Base: NewBase(repo),
	}
}

func (h *UnmatchedHandler) nowTime() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now().UTC()
}

// List handles GET /api/unmatched.
func (h *UnmatchedHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	staleOnly, err := ParseStrictBoolParam(r, "stale", false)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid stale parameter: must be a boolean"))
		return
	}

	includeAll, err := ParseStrictBoolParam(r, "all", false)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid all parameter: must be a boolean"))
		return
	}

	limit := appunmatched.DefaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid limit parameter: must be a positive integer"))
			return
		}
		if parsed > appunmatched.MaxLimit {
			parsed = appunmatched.MaxLimit
		}
		limit = parsed
	}

	result, err := appunmatched.List(h.repo, appunmatched.ListOptions{
		StaleOnly:  staleOnly,
		IncludeAll: includeAll,
		State:      r.URL.Query().Get("state"),
		Provider:   r.URL.Query().Get("provider"),
		Limit:      limit,
		Now:        h.nowTime(),
	})
	if err != nil {
		if errors.Is(err, appunmatched.ErrInvalidFilter) {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	for i := range result.Orders {
		result.Orders[i].Reason = httpsec.SanitizeDiagnosticText(result.Orders[i].Reason)
		result.Orders[i].Detail = httpsec.SanitizeDiagnosticText(result.Orders[i].Detail)
	}

	h.WriteJSON(w, http.StatusOK, dto.UnmatchedListResponse{
		StaleOnly:        result.StaleOnly,
		IncludeAll:       result.IncludeAll,
		Provider:         result.Provider,
		Summary:          result.Summary,
		Orders:           result.Orders,
		SuggestedRetries: result.SuggestedRetries,
	})
}

// Dismiss handles POST /api/unmatched/{orderId}/dismiss.
func (h *UnmatchedHandler) Dismiss(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	var req dto.DismissUnmatchedRequest
	if !h.decodeOptionalJSON(w, r, &req) {
		return
	}

	orderID, ok := decodePathParam(r, "orderId")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid order ID encoding"))
		return
	}
	res, err := appunmatched.Dismiss(h.repo, orderID, req.Reason, h.nowTime())
	if err != nil {
		switch {
		case errors.Is(err, appunmatched.ErrInvalidFilter):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		case errors.Is(err, appunmatched.ErrOrderNotFound):
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("unmatched order"))
		case errors.Is(err, appunmatched.ErrOrderNotOpen):
			h.WriteError(w, http.StatusConflict, dto.UnmatchedNotOpenError(err.Error()))
		default:
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.DismissUnmatchedResponse{
		OrderID:   res.OrderID,
		Reason:    res.Reason,
		Dismissed: res.Dismissed,
	})
}

// Clear handles POST /api/unmatched/clear.
func (h *UnmatchedHandler) Clear(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	var req dto.ClearUnmatchedRequest
	if !h.decodeOptionalJSON(w, r, &req) {
		return
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = defaultAPIClearReason
	}

	res, err := appunmatched.Clear(h.repo, appunmatched.ClearOptions{
		OlderThanDays: req.OlderThanDays,
		Provider:      req.Provider,
		Reason:        reason,
		Now:           h.nowTime(),
	})
	if err != nil {
		if errors.Is(err, appunmatched.ErrInvalidFilter) {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.ClearUnmatchedResponse{
		OlderThanDays:  res.OlderThanDays,
		Provider:       res.Provider,
		Reason:         res.Reason,
		DismissedCount: res.DismissedCount,
	})
}

func (h *UnmatchedHandler) decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		h.WriteError(w, http.StatusUnsupportedMediaType, dto.UnsupportedMediaTypeError("Content-Type must be application/json"))
		return false
	}
	if r.Body == nil {
		return true
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUnmatchedRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		h.writeDecodeError(w, err)
		return false
	}

	var extra struct{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		h.writeDecodeError(w, err)
		return false
	}
	return true
}

func (h *UnmatchedHandler) writeDecodeError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		h.WriteError(w, http.StatusRequestEntityTooLarge, dto.PayloadTooLargeError("request body too large"))
		return
	}
	h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid request body"))
}

// decodePathParam extracts a chi URL parameter and percent-unescapes it when
// chi routed on r.URL.RawPath (for example, percent-encoded colons in
// "homedepot-refund%3AWN123456"). When RawPath is empty, chi already routed on
// decoded r.URL.Path, so unescaping again would double-decode literal '%' signs.
func decodePathParam(r *http.Request, key string) (string, bool) {
	val := chi.URLParam(r, key)
	if r.URL != nil && r.URL.RawPath != "" {
		unescaped, err := url.PathUnescape(val)
		if err != nil {
			return "", false
		}
		return unescaped, true
	}
	return val, true
}
