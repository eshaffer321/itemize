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
	cfg          *config.Config
	discover     func(*config.Config) (targets.Discovery, error)
	effectiveCfg func() *config.Config
}

// NewProvidersHandler creates a providers handler backed by targets.Resolve.
// When effectiveCfg is non-nil and returns a non-nil *config.Config (for example
// owners.Service.EffectiveConfig), it is used in place of static cfg so live
// /api/owners mutations are reflected immediately.
func NewProvidersHandler(
	cfg *config.Config,
	discover func(*config.Config) (targets.Discovery, error),
	effectiveCfg func() *config.Config,
) *ProvidersHandler {
	return &ProvidersHandler{
		Base:         &Base{},
		cfg:          cfg,
		discover:     discover,
		effectiveCfg: effectiveCfg,
	}
}

// List handles GET /api/providers, returning all retail providers/accounts in
// canonical targets.AllProviders order.
func (h *ProvidersHandler) List(w http.ResponseWriter, _ *http.Request) {
	cfg := resolveEffectiveConfig(h.cfg, h.effectiveCfg)
	if h.discover == nil || cfg == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("provider discovery is not configured"))
		return
	}

	disc, err := h.discover(cfg)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	runnable, skipped, err := targets.Resolve(cfg, disc, targets.Filter{}, nil, nil)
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
				fixHint = httpsec.SanitizeDiagnosticText(targets.FixCommand(t.Provider, t.Account, targets.FixCookieFile(cfg, t.Provider)))
			}
			entries = append(entries, buildProviderTarget(
				cfg, t.Provider, t.Account, t.OwnerAccount(), t.DistinctLegacy, t.DisplayName, statusStr,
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
				fixHint = httpsec.SanitizeDiagnosticText(targets.FixCommand(s.Provider, s.Account, targets.FixCookieFile(cfg, s.Provider)))
			default:
				statusStr = "excluded"
				detail = string(s.Reason)
			}
			lookbackDays, maxOrders := targets.ResolveLimits(cfg, s.Provider, nil, nil)
			ownerAccount := config.ResolveDefaultAccount(cfg, s.Provider, s.Account)
			entries = append(entries, buildProviderTarget(
				cfg, s.Provider, s.Account, ownerAccount, false, s.DisplayName, statusStr,
				configured, lookbackDays, maxOrders, detail, fixHint,
			))
		}
	}

	h.WriteJSON(w, http.StatusOK, dto.ProvidersResponse{
		Providers: entries,
		Count:     len(entries),
	})
}

func buildProviderTarget(
	cfg *config.Config,
	provider, account, ownerAccount string,
	distinctLegacy bool,
	displayName, statusStr string,
	configured bool,
	lookbackDays, maxOrders int,
	detail, fixHint string,
) dto.ProviderTargetResponse {
	return dto.ProviderTargetResponse{
		Provider:         provider,
		Account:          account,
		Target:           targets.TargetKey(provider, account),
		DisplayName:      displayName,
		SupportsAccounts: targets.SupportsAccounts(provider),
		Enabled:          targets.IsProviderEnabled(cfg, provider),
		Configured:       configured,
		Status:           statusStr,
		LookbackDays:     lookbackDays,
		MaxOrders:        maxOrders,
		Owner:            cfg.ResolveTargetOwner(provider, ownerAccount, distinctLegacy),
		Detail:           detail,
		FixHint:          fixHint,
	}
}
