package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
)

// ConnectDeps supplies injectable configuration for ConnectHandler.
// Zero values default to appconnect.DefaultFlowTimeout.
type ConnectDeps struct {
	FlowTimeout time.Duration
}

// ConnectHandler exposes guided browser and paste login flows for Monarch and
// retail providers under /api/connect/*.
type ConnectHandler struct {
	*Base
	connectService *appconnect.Service
	logger         *slog.Logger
	deps           ConnectDeps
	lifecycle      flowLifecycle
}

// NewConnectHandler constructs a ConnectHandler with a server-scoped lifecycle
// context for background connect worker goroutines. Call Cancel and Wait during
// server shutdown so active flows close their browsers immediately while any
// in-progress credential commit finishes cleanly.
func NewConnectHandler(connectService *appconnect.Service, logger *slog.Logger, deps ConnectDeps) *ConnectHandler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if deps.FlowTimeout <= 0 {
		deps.FlowTimeout = appconnect.DefaultFlowTimeout
	}
	return &ConnectHandler{
		Base:           &Base{},
		connectService: connectService,
		logger:         logger,
		deps:           deps,
		lifecycle:      newFlowLifecycle(),
	}
}

// Cancel stops accepting new connect flows and cancels the server-scoped flow
// context non-blockingly so active non-committing flows exit immediately while
// detached commit writes remain free to finish. Safe to call multiple times.
func (h *ConnectHandler) Cancel() {
	h.lifecycle.cancel()
}

// Wait waits for any in-flight Start calls to finish registering, then asks
// connectService to cancel any remaining active flows and await all workers
// (including committing writes) bounded by ctx. Call Cancel before Wait.
func (h *ConnectHandler) Wait(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := h.lifecycle.wait(ctx); err != nil {
		return err
	}
	if h.connectService == nil {
		return nil
	}
	return h.connectService.CancelAllFlows(ctx)
}

// Targets handles GET /api/connect/targets.
func (h *ConnectHandler) Targets(w http.ResponseWriter, r *http.Request) {
	descs := h.connectService.Targets(r.Context())
	targets := make([]dto.ConnectTargetResponse, 0, len(descs))
	for _, desc := range descs {
		item := dto.ConnectTargetResponse{
			Name:             desc.Name,
			DisplayName:      desc.DisplayName,
			SupportsAccounts: desc.SupportsAccounts,
			SupportsPaste:    desc.SupportsPaste,
		}
		if desc.Status != nil {
			var accounts []string
			if desc.Status.Accounts != nil {
				accounts = append([]string{}, desc.Status.Accounts...)
			}
			item.Status = &dto.ConnectTargetStatusResponse{
				Connected: desc.Status.Connected,
				Accounts:  accounts,
				Source:    desc.Status.Source,
				ExpiresAt: desc.Status.ExpiresAt,
			}
		}
		targets = append(targets, item)
	}
	h.WriteJSON(w, http.StatusOK, dto.ConnectTargetsResponse{Targets: targets})
}

// Start handles POST /api/connect/{target}/start.
func (h *ConnectHandler) Start(w http.ResponseWriter, r *http.Request) {
	var req dto.StartConnectRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, true, &req) {
		return
	}

	target, ok := decodePathParam(r, "target")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid target encoding"))
		return
	}

	var pasteInput string
	if req.Paste != nil {
		pasteInput = strings.TrimSpace(*req.Paste)
		if pasteInput == "" {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("paste must be non-empty"))
			return
		}
	}

	baseCtx, ok := h.lifecycle.begin()
	if !ok {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("server is shutting down"))
		return
	}
	defer h.lifecycle.done()

	// Derive worker lifetime from baseCtx (server lifecycle), never r.Context(),
	// so the connect worker stays alive after 202 Accepted is flushed, while
	// AdmissionCtx cancels queued lock/replacement waits if the client leaves.
	snap, err := h.connectService.Start(baseCtx, appconnect.Request{
		Target:       target,
		Account:      strings.TrimSpace(req.Account),
		PasteInput:   pasteInput,
		AdmissionCtx: r.Context(),
		Timeout:      h.deps.FlowTimeout,
	})
	if err != nil {
		h.writeConnectStartError(w, target, baseCtx, r.Context(), err)
		return
	}

	h.WriteJSON(w, http.StatusAccepted, toConnectFlowResponse(snap))
}

func (h *ConnectHandler) writeConnectCommonError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, appconnect.ErrUnknownTarget):
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("unsupported connect target"))
	case errors.Is(err, appconnect.ErrAccountUnsupported):
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("target does not support account"))
	case errors.Is(err, appconnect.ErrAccountRequired):
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("target requires an account name"))
	case errors.Is(err, appconnect.ErrInvalidAccountName):
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid account name"))
	case errors.Is(err, appconnect.ErrFlowCommitting):
		h.WriteError(w, http.StatusConflict, dto.ConflictError("a connect flow for this target is currently completing"))
	default:
		return false
	}
	return true
}

func (h *ConnectHandler) writeConnectStartError(w http.ResponseWriter, target string, baseCtx, reqCtx context.Context, err error) {
	if h.writeConnectCommonError(w, err) {
		return
	}
	switch {
	case errors.Is(err, appconnect.ErrPasteUnsupported):
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("target does not support paste"))
	case errors.Is(err, appconnect.ErrFlowStillStopping):
		h.WriteError(w, http.StatusConflict, dto.ConflictError("previous connect flow for this target is still stopping"))
	case errors.Is(err, appconnect.ErrTooManyFlows):
		h.WriteError(w, http.StatusTooManyRequests, dto.TooManyRequestsError(err.Error()))
	case errors.Is(err, context.Canceled) && baseCtx.Err() != nil:
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("server is shutting down"))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded) && reqCtx.Err() != nil:
		h.WriteError(w, http.StatusConflict, dto.ConflictError("connect flow was cancelled before starting"))
	default:
		h.logger.Error("failed to start connect flow", "target", strings.ToLower(strings.TrimSpace(target)), "error", sanitizeAuthError(err))
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
	}
}

// FlowStatus handles GET /api/connect/flows/{flowId}.
func (h *ConnectHandler) FlowStatus(w http.ResponseWriter, r *http.Request) {
	flowID, ok := decodePathParam(r, "flowId")
	if !ok || strings.TrimSpace(flowID) == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("flow ID is required"))
		return
	}

	snap, err := h.connectService.FlowStatus(flowID)
	if err != nil {
		if errors.Is(err, appconnect.ErrFlowNotFound) {
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("connect flow"))
			return
		}
		h.logger.Error("failed to read connect flow status", "error", sanitizeAuthError(err))
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	h.WriteJSON(w, http.StatusOK, toConnectFlowResponse(snap))
}

// CancelFlow handles DELETE /api/connect/flows/{flowId}.
func (h *ConnectHandler) CancelFlow(w http.ResponseWriter, r *http.Request) {
	flowID, ok := decodePathParam(r, "flowId")
	if !ok || strings.TrimSpace(flowID) == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("flow ID is required"))
		return
	}

	if err := h.connectService.CancelFlow(flowID); err != nil {
		switch {
		case errors.Is(err, appconnect.ErrFlowNotFound):
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("connect flow"))
		case errors.Is(err, appconnect.ErrFlowNotCancellable):
			h.WriteError(w, http.StatusConflict, dto.ConflictError("connect flow cannot be cancelled"))
		default:
			h.logger.Error("failed to cancel connect flow", "error", sanitizeAuthError(err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.CancelConnectFlowResponse{
		FlowID:  strings.TrimSpace(flowID),
		State:   appconnect.StateCanceled,
		Message: "Connect flow cancelled successfully",
	})
}

// Disconnect handles DELETE /api/connect/{target}.
func (h *ConnectHandler) Disconnect(w http.ResponseWriter, r *http.Request) {
	target, ok := decodePathParam(r, "target")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid target encoding"))
		return
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid query string"))
		return
	}
	if len(q["account"]) > 1 {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("account query parameter must not be repeated"))
		return
	}
	account := strings.TrimSpace(q.Get("account"))

	summary, err := h.connectService.Disconnect(r.Context(), target, account)
	if err != nil {
		if h.writeConnectCommonError(w, err) {
			return
		}
		switch {
		case errors.Is(err, procguard.ErrLocked):
			h.WriteError(w, http.StatusConflict, dto.ConflictError("another operation is currently accessing credentials for this target"))
		case errors.Is(err, appconnect.ErrNotConnected):
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("connection"))
		default:
			h.logger.Error("failed to disconnect target", "target", strings.ToLower(strings.TrimSpace(target)), "error", sanitizeAuthError(err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	msg := fmt.Sprintf("Disconnected %s", summary.Target)
	if summary.Account != "" {
		msg = fmt.Sprintf("Disconnected %s (%s)", summary.Target, summary.Account)
	}
	h.WriteJSON(w, http.StatusOK, dto.DisconnectConnectResponse{
		Target:  summary.Target,
		Account: summary.Account,
		Message: msg,
	})
}

func toConnectFlowResponse(snap appconnect.FlowSnapshot) dto.ConnectFlowResponse {
	resp := dto.ConnectFlowResponse{
		FlowID:    snap.ID,
		Target:    snap.Target,
		Account:   snap.Account,
		State:     snap.State,
		Message:   sanitizeAuthErrorString(snap.Message),
		ExpiresAt: snap.ExpiresAt,
		Error:     sanitizeAuthErrorString(snap.Error),
	}
	if snap.Connection != nil {
		resp.Connection = &dto.ConnectConnectionResponse{
			Target:         snap.Connection.Target,
			Account:        snap.Connection.Account,
			StorageBackend: snap.Connection.StorageBackend,
			ExpiresAt:      snap.Connection.ExpiresAt,
			ShadowWarning:  httpsec.SanitizeDiagnosticText(snap.Connection.ShadowWarning),
			Details:        sanitizeConnectDetails(snap.Connection.Details),
		}
	}
	return resp
}

func sanitizeConnectDetails(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "profile_dir", "cookie_file", "storage_location", "path":
			continue
		}
		if s, ok := v.(string); ok {
			out[k] = sanitizeAuthErrorString(s)
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
