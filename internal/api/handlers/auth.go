package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	"github.com/eshaffer321/itemize/internal/api/dto"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

const apiKeyValidationTimeout = 15 * time.Second

var authURLWithQueryPattern = regexp.MustCompile(`https?://[^\s"'<>)\]}]+\?[^\s"'<>)\]}]*`)

type recordValidationError struct {
	fixHint string
	err     error
}

func (e *recordValidationError) Error() string { return e.err.Error() }
func (e *recordValidationError) Unwrap() error { return e.err }

// AuthDeps supplies injectable I/O dependencies for AuthHandler.
// Nil fields default to oauth.OpenBrowser, localprobe.Discover,
// localprobe.ProbeEndpoint, clients.ResolveBackendWithStore,
// clients.ResolveRecordBackend + HealthCheck, and auth.DefaultFlowTimeout.
type AuthDeps struct {
	OpenBrowser             func(ctx context.Context, targetURL string) error
	DiscoverLocal           func(ctx context.Context, opts localprobe.Options) []localprobe.Server
	ProbeLocal              func(ctx context.Context, spec localprobe.EndpointSpec, opts localprobe.Options) localprobe.Server
	ProbeOllamaCapabilities func(ctx context.Context, baseURL, model string, opts localprobe.Options) ([]string, bool)
	ResolveBackend          func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (clients.BackendResolution, error)
	ValidateRecord          func(ctx context.Context, rec credentials.Record) error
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
	lifecycle   flowLifecycle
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
	if deps.ValidateRecord == nil {
		deps.ValidateRecord = defaultValidateRecord(logger)
	}
	if deps.FlowTimeout <= 0 {
		deps.FlowTimeout = authsvc.DefaultFlowTimeout
	}
	return &AuthHandler{
		Base:        &Base{},
		authService: authService,
		appConfig:   appConfig,
		logger:      logger,
		deps:        deps,
		lifecycle:   newFlowLifecycle(),
	}
}

// Cancel stops accepting new OAuth flows, cancels the server-scoped flow
// context, and cancels every pending flow in authService so ephemeral loopback
// listeners close immediately. Safe to call multiple times.
func (h *AuthHandler) Cancel() {
	h.lifecycle.cancel()
	if h.authService != nil {
		h.authService.CancelAllFlows()
	}
}

// Wait blocks until all active background OAuth wait goroutines return or ctx
// expires. Call Cancel before Wait.
func (h *AuthHandler) Wait(ctx context.Context) error {
	return h.lifecycle.wait(ctx)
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

	baseCtx, ok := h.lifecycle.begin()
	if !ok {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("server is shutting down"))
		return
	}

	startedWorker := false
	defer func() {
		if !startedWorker {
			h.lifecycle.done()
		}
	}()

	// Derive from baseCtx (server lifecycle), never r.Context(), so the loopback
	// callback listener stays alive after 202 Accepted is flushed.
	flowCtx, flowCancel := context.WithTimeout(baseCtx, h.deps.FlowTimeout)
	flow, err := h.authService.StartLogin(flowCtx, provider, authsvc.LoginOptions{
		Model:   strings.TrimSpace(req.Model),
		Timeout: h.deps.FlowTimeout,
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
		case errors.Is(err, context.Canceled):
			h.WriteError(w, http.StatusConflict, dto.ConflictError("auth flow was cancelled before starting"))
		default:
			h.logger.Error("failed to start auth flow", "provider", provider, "error", sanitizeAuthError(err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	startedWorker = true
	go func() {
		defer h.lifecycle.done()
		defer flowCancel()
		if _, waitErr := flow.Wait(flowCtx); waitErr != nil {
			switch {
			case credentials.IsFallbackCleanupError(waitErr):
				h.logger.Warn("auth flow saved credential with fallback cleanup warning", "provider", provider, "flow_id", flow.ID)
			case !errors.Is(waitErr, context.Canceled) &&
				!errors.Is(waitErr, authsvc.ErrFlowExpired) &&
				(!errors.Is(waitErr, context.DeadlineExceeded) || flowCtx.Err() == nil):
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

	resp := dto.StartAuthResponse{
		FlowID:        flow.ID,
		Provider:      flow.Provider,
		Status:        "pending",
		AuthURL:       flow.AuthURL,
		RedirectURI:   flow.RedirectURI,
		ExpiresAt:     flow.ExpiresAt,
		BrowserOpened: browserOpened,
	}
	if snap, sErr := h.authService.FlowStatus(flow.ID); sErr == nil {
		if snap.State != "pending" {
			resp.Status = mapFlowStatus(snap.State)
			resp.AuthURL = ""
			resp.RedirectURI = ""
			resp.ExpiresAt = snap.ExpiresAt
		}
	} else if errors.Is(sErr, authsvc.ErrFlowNotFound) {
		// Terminal-flow pruning only evicts completed/failed/canceled/expired entries.
		resp.Status = "cancelled"
		resp.AuthURL = ""
		resp.RedirectURI = ""
	}
	h.WriteJSON(w, http.StatusAccepted, resp)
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
		Status:    mapFlowStatus(snap.State),
		ExpiresAt: snap.ExpiresAt,
	}
	switch snap.State {
	case "pending":
		resp.AuthURL = snap.AuthURL
		resp.RedirectURI = snap.RedirectURI
	case "completed":
		resp.Credential = snap.Credential
	case "failed":
		resp.Error = sanitizeAuthErrorString(snap.Error)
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
	if !authsvc.IsSupportedAIProvider(provider) {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("unsupported auth provider"))
		return
	}

	if err := h.authService.LogoutExisting(r.Context(), provider); err != nil {
		switch {
		case errors.Is(err, authsvc.ErrFlowNotCancellable):
			h.WriteError(w, http.StatusConflict, dto.ConflictError("an auth flow for this provider is currently completing"))
		case errors.Is(err, credentials.ErrNotFound):
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("credential"))
		default:
			h.logger.Error("failed to disconnect auth provider", "provider", provider, "error", sanitizeAuthError(err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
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
	verifyIn := localprobe.ModelVerifyInput{
		Kind:            kind,
		BaseURL:         spec.BaseURL,
		Model:           model,
		Server:          srv,
		RequireNative:   true,
		CompatReachable: srv.Reachable,
		HasCompatModels: srv.Reachable,
		CompatModels:    srv.Models,
		ProbeOllamaCaps: h.deps.ProbeOllamaCapabilities,
	}
	if srv.Reachable {
		// Verify OpenAI-compatible <base_url>/models model-list compatibility whenever
		// the native probe targeted a different path (e.g., Ollama without /v1 or
		// LM Studio with a trailing /models).
		if compatSpec, needCompat := localprobe.CompatEndpointSpec(spec); needCompat {
			compatSrv := h.deps.ProbeLocal(r.Context(), compatSpec, localprobe.Options{})
			verifyIn.CompatReachable = compatSrv.Reachable
			verifyIn.HasCompatModels = compatSrv.Reachable
			verifyIn.CompatModels = compatSrv.Models
			verifyIn.CompatErr = compatSrv.Err
		}
	}
	verdict := localprobe.VerifyModel(r.Context(), verifyIn)
	switch verdict.Status {
	case localprobe.ModelVerifyUnreachable:
		msg := "local server is unreachable"
		if verdict.Err != nil {
			msg = msg + ": " + sanitizeAuthError(verdict.Err)
		}
		h.WriteError(w, http.StatusUnprocessableEntity, dto.NewAPIError(dto.ErrCodeLocalServerUnreachable, msg))
		return
	case localprobe.ModelVerifyCompatUnreachable, localprobe.ModelVerifyCompatModelsMissing:
		msg := "local server OpenAI-compatible endpoint is unreachable"
		if verdict.Err != nil {
			msg = msg + ": " + sanitizeAuthError(verdict.Err)
		}
		h.WriteError(w, http.StatusUnprocessableEntity, dto.NewAPIError(dto.ErrCodeLocalServerUnreachable, msg))
		return
	case localprobe.ModelVerifyModelNotFound:
		msg := fmt.Sprintf("model %q was not found on %s", model, spec.Name)
		if verdict.FromCompat {
			msg = fmt.Sprintf("model %q was not found on %s OpenAI-compatible endpoint", model, spec.Name)
		}
		h.WriteError(w, http.StatusUnprocessableEntity, dto.NewAPIError(dto.ErrCodeModelNotFound, msg))
		return
	case localprobe.ModelVerifyNotCompletion:
		h.WriteError(w, http.StatusUnprocessableEntity, dto.ValidationError(
			fmt.Sprintf("model %q on %s does not support chat completion", model, spec.Name),
		))
		return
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

// SaveAPIKey handles POST /api/auth/api-key.
func (h *AuthHandler) SaveAPIKey(w http.ResponseWriter, r *http.Request) {
	var req dto.SaveAPIKeyRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, false, &req) {
		return
	}

	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	trimmedKey := strings.TrimSpace(req.APIKey)

	var validateErr error
	cred, err := h.authService.SaveAPIKey(r.Context(), req.Provider, req.APIKey, req.Model, func(ctx context.Context, rec credentials.Record) error {
		valCtx, valCancel := context.WithTimeout(ctx, apiKeyValidationTimeout)
		defer valCancel()
		if vErr := h.deps.ValidateRecord(valCtx, rec); vErr != nil {
			validateErr = vErr
			return vErr
		}
		return nil
	})

	if validateErr != nil {
		msg := sanitizeAuthErrorWithSecret(validateErr, trimmedKey)
		if isUpstreamConnectivityError(validateErr) {
			h.WriteError(w, http.StatusBadGateway, dto.BadGatewayError(fmt.Sprintf("could not reach %s to verify API key: %s", provider, msg)))
			return
		}
		hint := validationFixHint(provider, validateErr)
		if hint != "" && !strings.Contains(msg, hint) {
			msg = fmt.Sprintf("%s (%s)", msg, hint)
		}
		h.WriteError(w, http.StatusUnprocessableEntity, dto.ValidationError(msg))
		return
	}

	var cleanupWarning string
	if err != nil {
		switch {
		case errors.Is(err, authsvc.ErrUnsupportedAPIKeyProvider):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("provider must be openai, anthropic, gemini, or openrouter"))
			return
		case errors.Is(err, authsvc.ErrInvalidInput):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(sanitizeAuthErrorWithSecret(err, trimmedKey)))
			return
		case errors.Is(err, authsvc.ErrFlowNotCancellable):
			h.WriteError(w, http.StatusConflict, dto.ConflictError("an auth flow for this provider is currently completing"))
			return
		case credentials.IsFallbackCleanupError(err):
			h.logger.Warn("saved API key credential with fallback cleanup warning", "provider", provider)
			cleanupWarning = sanitizeAuthErrorWithSecret(err, trimmedKey)
		default:
			h.logger.Error("failed to save API key credential", "provider", provider, "error", sanitizeAuthErrorWithSecret(err, trimmedKey))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
			return
		}
	}

	effective := h.buildEffectiveBackend()
	if cleanupWarning != "" {
		effective.Warnings = append(effective.Warnings, cleanupWarning)
	}
	shadowWarning := h.buildShadowWarning(credentials.Record{
		Provider: cred.Provider,
		Kind:     cred.Kind,
		Model:    cred.Model,
	}, cred.Model)

	h.WriteJSON(w, http.StatusOK, dto.SaveAPIKeyResponse{
		Credential:       cred,
		EffectiveBackend: effective,
		ShadowWarning:    shadowWarning,
	})
}

// SetActive handles PUT /api/auth/active.
func (h *AuthHandler) SetActive(w http.ResponseWriter, r *http.Request) {
	var req dto.SetActiveAuthRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, false, &req) {
		return
	}

	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	cred, localBaseURL, err := h.authService.SwitchActive(r.Context(), req.Provider, req.Model)

	var cleanupWarning string
	if err != nil {
		switch {
		case errors.Is(err, authsvc.ErrUnsupportedProvider), errors.Is(err, credentials.ErrNonAIProvider):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("unsupported auth provider"))
			return
		case errors.Is(err, authsvc.ErrInvalidInput):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(sanitizeAuthError(err)))
			return
		case errors.Is(err, credentials.ErrNotFound):
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("credential"))
			return
		case errors.Is(err, authsvc.ErrFlowNotCancellable):
			h.WriteError(w, http.StatusConflict, dto.ConflictError("an auth flow for this provider is currently completing"))
			return
		case errors.Is(err, credentials.ErrCredentialExpired):
			h.WriteError(w, http.StatusUnprocessableEntity, dto.ValidationError(fmt.Sprintf("saved %s credential has expired; re-authenticate first", provider)))
			return
		case errors.Is(err, credentials.ErrCredentialMissingSecret):
			h.WriteError(w, http.StatusUnprocessableEntity, dto.ValidationError(fmt.Sprintf("saved %s credential has no secret; re-authenticate first", provider)))
			return
		case errors.Is(err, credentials.ErrLocalModelRequired):
			h.WriteError(w, http.StatusUnprocessableEntity, dto.ValidationError(fmt.Sprintf("saved %s credential requires a non-empty model name", provider)))
			return
		case credentials.IsFallbackCleanupError(err):
			h.logger.Warn("switched active AI provider with fallback cleanup warning", "provider", provider)
			cleanupWarning = sanitizeAuthError(err)
		default:
			h.logger.Error("failed to switch active AI provider", "provider", provider, "error", sanitizeAuthError(err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
			return
		}
	}

	effective := h.buildEffectiveBackend()
	if cleanupWarning != "" {
		effective.Warnings = append(effective.Warnings, cleanupWarning)
	}
	shadowWarning := h.buildShadowWarning(credentials.Record{
		Provider: cred.Provider,
		Kind:     cred.Kind,
		Model:    cred.Model,
		BaseURL:  localBaseURL,
	}, cred.Model)

	h.WriteJSON(w, http.StatusOK, dto.SetActiveAuthResponse{
		ActiveProvider:   cred.Provider,
		Credential:       cred,
		EffectiveBackend: effective,
		ShadowWarning:    shadowWarning,
	})
}

func defaultValidateRecord(logger *slog.Logger) func(ctx context.Context, rec credentials.Record) error {
	return func(ctx context.Context, rec credentials.Record) error {
		res, err := clients.ResolveRecordBackend(rec, logger)
		if err != nil {
			return &recordValidationError{fixHint: res.FixHint, err: err}
		}
		if err := res.Backend.HealthCheck(ctx); err != nil {
			return &recordValidationError{fixHint: res.FixHint, err: err}
		}
		return nil
	}
}

func isUpstreamConnectivityError(err error) bool {
	var apiErr *llmerr.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= http.StatusInternalServerError || apiErr.StatusCode == http.StatusTooManyRequests
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func validationFixHint(provider string, err error) string {
	var recErr *recordValidationError
	if errors.As(err, &recErr) && strings.TrimSpace(recErr.fixHint) != "" {
		return sanitizeAuthErrorString(recErr.fixHint)
	}
	switch provider {
	case credentials.ProviderOpenAI:
		return "verify your OpenAI API key at " + clients.OpenAIKeysURL
	case credentials.ProviderAnthropic:
		return "verify your Anthropic API key at " + clients.AnthropicKeysURL
	case credentials.ProviderGemini:
		return "verify your Google AI Studio API key at " + clients.GeminiKeysURL
	case credentials.ProviderOpenRouter:
		return "verify your OpenRouter key or run 'itemize auth login openrouter'"
	default:
		return ""
	}
}

func (h *AuthHandler) buildShadowWarning(saved credentials.Record, expectedModel string) string {
	shadow := clients.InspectRecordShadow(h.appConfig, h.authService.Store(), saved, expectedModel, nil)
	if !shadow.Shadowed {
		return ""
	}

	var b strings.Builder
	switch {
	case shadow.ResolveErr != nil:
		fmt.Fprintf(&b, "Active configuration overrides saved %s (%s)", saved.Provider, sanitizeAuthError(shadow.ResolveErr))
	case shadow.EffectiveProvider != "":
		isLocalSaved := saved.Provider == credentials.ProviderOllama || saved.Provider == credentials.ProviderLMStudio
		if isLocalSaved && strings.TrimSpace(saved.BaseURL) != "" &&
			shadow.EffectiveProvider == saved.Provider &&
			strings.TrimSpace(shadow.EffectiveModel) == strings.TrimSpace(expectedModel) {
			fmt.Fprintf(&b, "Saved %s endpoint (%s) is shadowed by %s [source: %s]",
				saved.Provider, httpsec.FormatEndpoint(saved.BaseURL), httpsec.FormatEndpoint(shadow.EffectiveEndpoint), shadow.EffectiveSource)
		} else if shadow.EffectiveModel != "" {
			fmt.Fprintf(&b, "Saved %s is currently shadowed by %s (%s) [source: %s]",
				saved.Provider, shadow.EffectiveProvider, shadow.EffectiveModel, shadow.EffectiveSource)
		} else {
			fmt.Fprintf(&b, "Saved %s is currently shadowed by %s [source: %s]",
				saved.Provider, shadow.EffectiveProvider, shadow.EffectiveSource)
		}
	default:
		fmt.Fprintf(&b, "Saved %s is currently shadowed by active configuration", saved.Provider)
	}

	if len(shadow.EnvVars) > 0 {
		fmt.Fprintf(&b, "; unset %s", strings.Join(shadow.EnvVars, " "))
	}
	if len(shadow.YAMLKeys) > 0 {
		fmt.Fprintf(&b, "; update or remove in config.yaml: %s", strings.Join(shadow.YAMLKeys, ", "))
	}
	return sanitizeAuthErrorString(b.String())
}

func mapFlowStatus(state string) string {
	switch state {
	case "pending", "committing":
		return "pending"
	case "canceled":
		return "cancelled"
	default:
		return state
	}
}

func (h *AuthHandler) buildEffectiveBackend() dto.EffectiveBackendResponse {
	summary := clients.DescribeEffectiveBackend(h.appConfig, h.authService.Store(), slog.New(slog.DiscardHandler), h.deps.ResolveBackend)
	var warnings []string
	for _, w := range summary.Warnings {
		if cleaned := httpsec.SanitizeDiagnosticText(w); cleaned != "" {
			warnings = append(warnings, cleaned)
		}
	}
	source := summary.PrecedenceSource
	if source == "" {
		source = "none"
	}
	out := dto.EffectiveBackendResponse{
		Provider:         summary.Provider,
		Model:            summary.Model,
		Endpoint:         summary.Endpoint,
		Configured:       summary.Configured,
		PrecedenceSource: source,
		FixHint:          httpsec.SanitizeDiagnosticText(summary.FixHint),
		Warnings:         warnings,
	}
	if !summary.Configured && summary.Err != nil {
		out.Error = sanitizeAuthError(summary.Err)
	}
	return out
}

func sanitizeAuthError(err error) string {
	if err == nil {
		return ""
	}
	return sanitizeAuthErrorString(httpsec.SanitizeTransportError(err).Error())
}

func sanitizeAuthErrorWithSecret(err error, secret string) string {
	out := sanitizeAuthError(err)
	if secret != "" {
		out = strings.ReplaceAll(out, secret, "[redacted]")
	}
	return out
}

func sanitizeAuthErrorString(s string) string {
	if s == "" {
		return ""
	}
	out := authURLWithQueryPattern.ReplaceAllStringFunc(s, func(match string) string {
		return httpsec.FormatEndpoint(match)
	})
	return httpsec.SanitizeDiagnosticText(out)
}
