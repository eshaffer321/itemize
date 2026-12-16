package handlers

import (
	"net/http"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// ProvidersHandler handles GET /api/providers requests.
type ProvidersHandler struct {
	*Base
	cfg           *config.Config
	discover      func(*config.Config) (targets.Discovery, error)
	ownerResolver func(provider, account string) string
}

// NewProvidersHandler creates a providers handler backed by targets.Resolve.
// When ownerResolver is non-nil it is used in place of cfg.ResolveOwner so live
// /api/owners mutations are reflected without data races.
func NewProvidersHandler(
	cfg *config.Config,
	discover func(*config.Config) (targets.Discovery, error),
	ownerResolver func(provider, account string) string,
) *ProvidersHandler {
	return &ProvidersHandler{
		Base:          &Base{},
		cfg:           cfg,
		discover:      discover,
		ownerResolver: ownerResolver,
	}
}

// List handles GET /api/providers, returning all retail providers/accounts in
// canonical targets.AllProviders order.
func (h *ProvidersHandler) List(w http.ResponseWriter, _ *http.Request) {
	if h.discover == nil || h.cfg == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("provider discovery is not configured"))
		return
	}

	disc, err := h.discover(h.cfg)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	runnable, skipped, err := targets.Resolve(h.cfg, disc, targets.Filter{}, nil, nil)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	entries := make([]dto.ProviderTargetResponse, 0, len(runnable)+len(skipped))
	for _, provider := range targets.AllProviders {
		for _, t := range runnable {
			if t.Provider != provider {
				continue
			}
			statusStr := "configured"
			detail := ""
			fixHint := ""
			if !t.Configured {
				statusStr = "not_configured"
				detail = httpsec.SanitizeDiagnosticText(t.UnconfiguredDetail)
				fixHint = httpsec.SanitizeDiagnosticText(targets.FixCommand(t.Provider, t.Account, targets.FixCookieFile(h.cfg, t.Provider)))
			}
			entries = append(entries, h.buildProviderTarget(
				t.Provider, t.Account, t.DisplayName, statusStr,
				t.Configured, t.LookbackDays, t.MaxOrders, detail, fixHint,
			))
		}

		for _, s := range skipped {
			if s.Provider != provider {
				continue
			}
			var statusStr string
			configured := false
			detail := httpsec.SanitizeDiagnosticText(s.Detail)
			fixHint := ""
			switch s.Reason {
			case targets.SkipDisabled:
				statusStr = "disabled"
				configured = disc.HasCredentials(s.Provider)
				detail = string(s.Reason)
			case targets.SkipNotConfigured:
				statusStr = "not_configured"
				fixHint = httpsec.SanitizeDiagnosticText(targets.FixCommand(s.Provider, s.Account, targets.FixCookieFile(h.cfg, s.Provider)))
			default:
				statusStr = "excluded"
				detail = string(s.Reason)
			}
			lookbackDays, maxOrders := targets.ResolveLimits(h.cfg, s.Provider, nil, nil)
			entries = append(entries, h.buildProviderTarget(
				s.Provider, s.Account, s.DisplayName, statusStr,
				configured, lookbackDays, maxOrders, detail, fixHint,
			))
		}
	}

	h.WriteJSON(w, http.StatusOK, dto.ProvidersResponse{
		Providers: entries,
		Count:     len(entries),
	})
}

func (h *ProvidersHandler) buildProviderTarget(
	provider, account, displayName, statusStr string,
	configured bool,
	lookbackDays, maxOrders int,
	detail, fixHint string,
) dto.ProviderTargetResponse {
	var owner string
	if h.ownerResolver != nil {
		owner = h.ownerResolver(provider, account)
	} else {
		owner = h.cfg.ResolveOwner(provider, account)
	}
	return dto.ProviderTargetResponse{
		Provider:         provider,
		Account:          account,
		Target:           targets.TargetKey(provider, account),
		DisplayName:      displayName,
		SupportsAccounts: targets.SupportsAccounts(provider),
		Enabled:          targets.IsProviderEnabled(h.cfg, provider),
		Configured:       configured,
		Status:           statusStr,
		LookbackDays:     lookbackDays,
		MaxOrders:        maxOrders,
		Owner:            owner,
		Detail:           detail,
		FixHint:          fixHint,
	}
}
