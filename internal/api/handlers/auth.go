package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	"github.com/eshaffer321/itemize/internal/api/dto"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

var (
	authURLWithQueryPattern = regexp.MustCompile(`https?://[^\s"'<>)\]}]+\?[^\s"'<>)\]}]*`)
	authCodeVerifierKV      = regexp.MustCompile(`(?i)\b(code_verifier)\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'&,;)]+)`)
	authCodeVerifierJSON    = regexp.MustCompile(`(?i)("code_verifier"\s*:\s*)"((?:\\.|[^"\\])*)"`)
)

// AuthDeps supplies injectable I/O dependencies for AuthHandler.
// Nil fields default to oauth.OpenBrowser, localprobe.Discover,
// localprobe.ProbeEndpoint, clients.ResolveBackendWithStore, and
// auth.DefaultFlowTimeout.
type AuthDeps struct {
	OpenBrowser             func(ctx context.Context, targetURL string) error
	DiscoverLocal           func(ctx context.Context, opts localprobe.Options) []localprobe.Server
	ProbeLocal              func(ctx context.Context, spec localprobe.EndpointSpec, opts localprobe.Options) localprobe.Server
	ProbeOllamaCapabilities func(ctx context.Context, baseURL, model string, opts localprobe.Options) ([]string, bool)
	ResolveBackend          func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (clients.BackendResolution, error)
	FlowTimeout             time.Duration
}

// AuthHandler exposes local AI provider authentication, OAuth PKCE flow
// management, and Ollama/LM Studio discovery/selection under /api/auth/*.
type AuthHandler struct {
	*Base
	authService *authsvc.Service
	appConfig   *config.Config
	logger      *slog.Logger
	deps        AuthDeps

	mu         sync.Mutex
	baseCtx    context.Context
	baseCancel context.CancelFunc
	closed     bool
	wg         sync.WaitGroup
}

// NewAuthHandler constructs an AuthHandler with a server-scoped lifecycle
// context for background OAuth wait goroutines. Call Cancel and Wait during
// server shutdown so in-flight loopback listeners close immediately.
func NewAuthHandler(authService *authsvc.Service, appConfig *config.Config, logger *slog.Logger, deps AuthDeps) *AuthHandler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if deps.OpenBrowser == nil {
		deps.OpenBrowser = oauth.OpenBrowser
	}
	if deps.DiscoverLocal == nil {
		deps.DiscoverLocal = localprobe.Discover
	}
	if deps.ProbeLocal == nil {
		deps.ProbeLocal = localprobe.ProbeEndpoint
	}
	if deps.ProbeOllamaCapabilities == nil {
		deps.ProbeOllamaCapabilities = localprobe.ProbeOllamaModelCapabilities
	}
	if deps.ResolveBackend == nil {
		deps.ResolveBackend = clients.ResolveBackendWithStore
	}
	if deps.FlowTimeout <= 0 {
		deps.FlowTimeout = authsvc.DefaultFlowTimeout
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &AuthHandler{
		Base:        &Base{},
		authService: authService,
		appConfig:   appConfig,
		logger:      logger,
		deps:        deps,
		baseCtx:     baseCtx,
		baseCancel:  baseCancel,
	}
}

// Cancel stops accepting new OAuth flows, cancels the server-scoped flow
// context, and cancels every pending flow in authService so ephemeral loopback
// listeners close immediately. Safe to call multiple times.
func (h *AuthHandler) Cancel() {
	h.mu.Lock()
	h.closed = true
	cancel := h.baseCancel
	h.baseCancel = nil
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if h.authService != nil {
		h.authService.CancelAllFlows()
	}
}

// Wait blocks until all active background OAuth wait goroutines return or ctx
// expires. Call Cancel before Wait.
func (h *AuthHandler) Wait(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.wg.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Status handles GET /api/auth/status.
func (h *AuthHandler) Status(w http.ResponseWriter, r *http.Request) {
	st, err := h.authService.Status(r.Context())
	if err != nil {
		h.logger.Error("failed to read auth status", "error", sanitizeAuthError(err))
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}
	registered := st.RegisteredProviders
	if registered == nil {
		registered = []string{}
	}
	creds := st.Credentials
	if creds == nil {
		creds = []credentials.RedactedStatus{}
	}
	h.WriteJSON(w, http.StatusOK, dto.AuthStatusResponse{
		Storage:             st.Store.Backend,
		ActiveProvider:      st.ActiveProvider,
		RegisteredProviders: registered,
		Credentials:         creds,
		EffectiveBackend:    h.buildEffectiveBackend(),
	})
}

// Start handles POST /api/auth/{provider}/start.
func (h *AuthHandler) Start(w http.ResponseWriter, r *http.Request) {
	var req dto.StartAuthRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, true, &req) {
		return
	}

	rawProvider, ok := decodePathParam(r, "provider")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid provider encoding"))
		return
	}
	provider := strings.ToLower(strings.TrimSpace(rawProvider))
	if _, registered := h.authService.Provider(provider); !registered {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("unsupported auth provider"))
		return
	}

	openBrowser := req.OpenBrowser != nil && *req.OpenBrowser

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("server is shutting down"))
		return
	}
	baseCtx := h.baseCtx
	h.wg.Add(1)
	h.mu.Unlock()

	startedWorker := false
	defer func() {
		if !startedWorker {
			h.wg.Done()
		}
	}()

	// Derive from baseCtx (server lifecycle), never r.Context(), so the loopback
	// callback listener stays alive after 202 Accepted is flushed.
	flowCtx, flowCancel := context.WithTimeout(baseCtx, h.deps.FlowTimeout)
	flow, err := h.authService.StartLogin(flowCtx, provider, authsvc.LoginOptions{
		Model:     strings.TrimSpace(req.Model),
		NoBrowser: !openBrowser,
		Timeout:   h.deps.FlowTimeout,
	})
	if err != nil {
		flowCancel()
		switch {
		case errors.Is(err, authsvc.ErrUnknownProvider):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("unsupported auth provider"))
		case errors.Is(err, authsvc.ErrTooManyFlows):
			h.WriteError(w, http.StatusTooManyRequests, dto.TooManyRequestsError(err.Error()))
		case errors.Is(err, context.Canceled) && baseCtx.Err() != nil:
			h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("server is shutting down"))
		default:
			h.logger.Error("failed to start auth flow", "provider", provider, "error", sanitizeAuthError(err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	startedWorker = true
	go func() {
		defer h.wg.Done()
		defer flowCancel()
		if _, waitErr := flow.Wait(flowCtx); waitErr != nil {
			switch {
			case credentials.IsFallbackCleanupError(waitErr):
				h.logger.Warn("auth flow saved credential with fallback cleanup warning", "provider", provider, "flow_id", flow.ID)
			case !errors.Is(waitErr, context.Canceled) && !errors.Is(waitErr, context.DeadlineExceeded):
				h.logger.Debug("auth flow ended with error", "provider", provider, "flow_id", flow.ID, "error", sanitizeAuthError(waitErr))
			}
		}
	}()

	browserOpened := false
	if openBrowser && flow.AuthURL != "" {
		if openErr := h.deps.OpenBrowser(r.Context(), flow.AuthURL); openErr != nil {
			h.logger.Debug("failed to launch browser for auth flow", "provider", provider, "flow_id", flow.ID, "error", sanitizeAuthError(openErr))
		} else {
			browserOpened = true
		}
	}

	h.WriteJSON(w, http.StatusAccepted, dto.StartAuthResponse{
		FlowID:        flow.ID,
		Provider:      flow.Provider,
		Status:        "pending",
		AuthURL:       flow.AuthURL,
		RedirectURI:   flow.RedirectURI,
		ExpiresAt:     flow.ExpiresAt,
		BrowserOpened: browserOpened,
	})
}

// FlowStatus handles GET /api/auth/flows/{flowId}.
func (h *AuthHandler) FlowStatus(w http.ResponseWriter, r *http.Request) {
	flowID, ok := decodePathParam(r, "flowId")
	if !ok || strings.TrimSpace(flowID) == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("flow ID is required"))
		return
	}

	snap, err := h.authService.FlowStatus(flowID)
	if err != nil {
		if errors.Is(err, authsvc.ErrFlowNotFound) {
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("auth flow"))
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	resp := dto.AuthFlowResponse{
		FlowID:    snap.ID,
		Provider:  snap.Provider,
		ExpiresAt: snap.ExpiresAt,
	}
	switch snap.State {
	case "pending":
		resp.Status = "pending"
		resp.AuthURL = snap.AuthURL
		resp.RedirectURI = snap.RedirectURI
	case "committing":
		resp.Status = "pending"
	case "completed":
		resp.Status = "completed"
		resp.Credential = snap.Credential
	case "failed":
		resp.Status = "failed"
		resp.Error = sanitizeAuthErrorString(snap.Error)
	case "canceled":
		resp.Status = "cancelled"
	case "expired":
		resp.Status = "expired"
	default:
		resp.Status = snap.State
	}

	h.WriteJSON(w, http.StatusOK, resp)
}

// CancelFlow handles DELETE /api/auth/flows/{flowId}.
func (h *AuthHandler) CancelFlow(w http.ResponseWriter, r *http.Request) {
	flowID, ok := decodePathParam(r, "flowId")
	if !ok || strings.TrimSpace(flowID) == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("flow ID is required"))
		return
	}

	if err := h.authService.CancelFlow(flowID); err != nil {
		switch {
		case errors.Is(err, authsvc.ErrFlowNotFound):
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("auth flow"))
		case errors.Is(err, authsvc.ErrFlowNotCancellable):
			h.WriteError(w, http.StatusConflict, dto.ConflictError("auth flow cannot be cancelled"))
		default:
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.CancelAuthFlowResponse{
		FlowID:  strings.TrimSpace(flowID),
		Status:  "cancelled",
		Message: "Auth flow cancelled successfully",
	})
}

// Disconnect handles DELETE /api/auth/{provider}.
func (h *AuthHandler) Disconnect(w http.ResponseWriter, r *http.Request) {
	rawProvider, ok := decodePathParam(r, "provider")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid provider encoding"))
		return
	}
	provider := strings.ToLower(strings.TrimSpace(rawProvider))
	if !isDisconnectableAIProvider(provider) {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("unsupported auth provider"))
		return
	}

	rec, err := h.authService.Store().Get(r.Context(), provider)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("credential"))
			return
		}
		h.logger.Error("failed to look up credential before disconnect", "provider", provider, "error", sanitizeAuthError(err))
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}
	if rec == nil {
		h.WriteError(w, http.StatusNotFound, dto.NotFoundError("credential"))
		return
	}

	if err := h.authService.Logout(r.Context(), provider); err != nil {
		if errors.Is(err, authsvc.ErrFlowNotCancellable) {
			h.WriteError(w, http.StatusConflict, dto.ConflictError("an auth flow for this provider is currently completing"))
			return
		}
		h.logger.Error("failed to disconnect auth provider", "provider", provider, "error", sanitizeAuthError(err))
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.DisconnectAuthResponse{
		Provider: provider,
		Message:  fmt.Sprintf("Removed saved credentials for %s", provider),
	})
}

// DiscoverLocal handles GET /api/auth/local/discover.
func (h *AuthHandler) DiscoverLocal(w http.ResponseWriter, r *http.Request) {
	discovered := h.deps.DiscoverLocal(r.Context(), localprobe.Options{})
	servers := make([]dto.LocalServerResponse, 0, len(discovered))
	for _, srv := range discovered {
		selectable := srv.SelectableModels()
		models := make([]string, len(selectable))
		copy(models, selectable)
		entry := dto.LocalServerResponse{
			Kind:             string(srv.Kind),
			Name:             srv.Name,
			BaseURL:          httpsec.FormatEndpoint(srv.BaseURL),
			Reachable:        srv.Reachable,
			Models:           models,
			RecommendedModel: srv.RecommendedModel,
		}
		if !srv.Reachable && srv.Err != nil {
			entry.Error = sanitizeAuthError(srv.Err)
		}
		servers = append(servers, entry)
	}
	h.WriteJSON(w, http.StatusOK, dto.LocalDiscoverResponse{Servers: servers})
}

// SelectLocal handles POST /api/auth/local/select.
func (h *AuthHandler) SelectLocal(w http.ResponseWriter, r *http.Request) {
	var req dto.SelectLocalRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, false, &req) {
		return
	}

	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider != credentials.ProviderOllama && provider != credentials.ProviderLMStudio {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("provider must be ollama or lmstudio"))
		return
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("model is required"))
		return
	}

	kind := localprobe.Kind(provider)
	spec, ok := localprobe.EndpointSpecForBaseURL(kind, req.BaseURL)
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid or non-loopback base_url"))
		return
	}

	srv := h.deps.ProbeLocal(r.Context(), spec, localprobe.Options{})
	if !srv.Reachable {
		msg := "local server is unreachable"
		if srv.Err != nil {
			msg = msg + ": " + sanitizeAuthError(srv.Err)
		}
		h.WriteError(w, http.StatusUnprocessableEntity, dto.NewAPIError(dto.ErrCodeLocalServerUnreachable, msg))
		return
	}

	// Verify the OpenAI-compatible <base_url>/models endpoint whenever the native
	// probe targeted a different path (e.g., Ollama without /v1 or LM Studio with
	// a trailing /models), so we never save a base_url that 404s on /chat/completions.
	compatProbeURL := strings.TrimRight(spec.BaseURL, "/") + "/models"
	if compatProbeURL != spec.ProbeURL {
		compatSrv := h.deps.ProbeLocal(r.Context(), localprobe.EndpointSpec{
			Kind:     localprobe.KindLMStudio,
			Name:     spec.Name,
			ProbeURL: compatProbeURL,
			BaseURL:  spec.BaseURL,
		}, localprobe.Options{})
		if !compatSrv.Reachable {
			msg := "local server OpenAI-compatible endpoint is unreachable"
			if compatSrv.Err != nil {
				msg = msg + ": " + sanitizeAuthError(compatSrv.Err)
			}
			h.WriteError(w, http.StatusUnprocessableEntity, dto.NewAPIError(dto.ErrCodeLocalServerUnreachable, msg))
			return
		}
	}

	if !localprobe.HasModel(kind, srv.Models, model) {
		h.WriteError(w, http.StatusUnprocessableEntity, dto.NewAPIError(
			dto.ErrCodeModelNotFound,
			fmt.Sprintf("model %q was not found on %s", model, spec.Name),
		))
		return
	}
	if srv.IsKnownNonCompletionModel(model) {
		h.WriteError(w, http.StatusUnprocessableEntity, dto.ValidationError(
			fmt.Sprintf("model %q on %s does not support chat completion", model, spec.Name),
		))
		return
	}
	if kind == localprobe.KindOllama && !srv.CapabilitiesKnown {
		if caps, capsOK := h.deps.ProbeOllamaCapabilities(r.Context(), spec.BaseURL, model, localprobe.Options{}); capsOK && !slices.Contains(caps, "completion") {
			h.WriteError(w, http.StatusUnprocessableEntity, dto.ValidationError(
				fmt.Sprintf("model %q on %s does not support chat completion", model, spec.Name),
			))
			return
		}
	}

	cred, err := h.authService.SelectLocal(r.Context(), provider, spec.BaseURL, model)
	var cleanupWarning string
	if err != nil {
		if !credentials.IsFallbackCleanupError(err) {
			h.logger.Error("failed to save local provider selection", "provider", provider, "error", sanitizeAuthError(err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
			return
		}
		h.logger.Warn("saved local provider selection with fallback cleanup warning", "provider", provider)
		cleanupWarning = sanitizeAuthError(err)
	}

	effective := h.buildEffectiveBackend()
	if cleanupWarning != "" {
		effective.Warnings = append(effective.Warnings, cleanupWarning)
	}

	h.WriteJSON(w, http.StatusOK, dto.SelectLocalResponse{
		Credential:       cred,
		EffectiveBackend: effective,
	})
}

func (h *AuthHandler) buildEffectiveBackend() dto.EffectiveBackendResponse {
	cfg := h.appConfig
	if cfg == nil {
		cfg = &config.Config{}
	}
	res, err := h.deps.ResolveBackend(cfg, h.authService.Store(), slog.New(slog.DiscardHandler))
	var warnings []string
	for _, w := range res.Warnings {
		if cleaned := httpsec.SanitizeDiagnosticText(w); cleaned != "" {
			warnings = append(warnings, cleaned)
		}
	}
	if err != nil || res.Backend == nil {
		out := dto.EffectiveBackendResponse{
			Configured:       false,
			PrecedenceSource: "none",
			FixHint:          httpsec.SanitizeDiagnosticText(res.FixHint),
			Warnings:         warnings,
		}
		if err != nil {
			out.Error = sanitizeAuthError(err)
		}
		return out
	}
	info := res.Backend.Info()
	source := res.Source
	if source == "" {
		source = "none"
	}
	return dto.EffectiveBackendResponse{
		Provider:         info.Provider,
		Model:            info.Model,
		Endpoint:         httpsec.FormatEndpoint(res.Backend.Endpoint()),
		Configured:       true,
		PrecedenceSource: source,
		FixHint:          httpsec.SanitizeDiagnosticText(res.FixHint),
		Warnings:         warnings,
	}
}

func isDisconnectableAIProvider(provider string) bool {
	switch provider {
	case credentials.ProviderChatGPT,
		credentials.ProviderOpenRouter,
		credentials.ProviderOllama,
		credentials.ProviderLMStudio,
		credentials.ProviderOpenAI,
		credentials.ProviderAnthropic,
		credentials.ProviderGemini:
		return true
	default:
		return false
	}
}

func sanitizeAuthError(err error) string {
	if err == nil {
		return ""
	}
	return sanitizeAuthErrorString(httpsec.SanitizeTransportError(err).Error())
}

func sanitizeAuthErrorString(s string) string {
	if s == "" {
		return ""
	}
	out := authURLWithQueryPattern.ReplaceAllStringFunc(s, func(match string) string {
		return httpsec.FormatEndpoint(match)
	})
	out = authCodeVerifierJSON.ReplaceAllString(out, `$1"[redacted]"`)
	out = authCodeVerifierKV.ReplaceAllString(out, `$1=[redacted]`)
	return httpsec.SanitizeDiagnosticText(out)
}
