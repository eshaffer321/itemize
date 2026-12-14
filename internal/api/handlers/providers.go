package handlers

import (
	"net/http"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// ProvidersHandler handles GET /api/providers requests.
type ProvidersHandler struct {
	*Base
	cfg      *config.Config
	discover func(*config.Config) (targets.Discovery, error)
}

// NewProvidersHandler creates a providers handler backed by targets.Resolve.
func NewProvidersHandler(cfg *config.Config, discover func(*config.Config) (targets.Discovery, error)) *ProvidersHandler {
	return &ProvidersHandler{
		Base:     &Base{},
		cfg:      cfg,
		discover: discover,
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
				detail = sanitizeDiagnosticText(t.UnconfiguredDetail)
				fixHint = sanitizeDiagnosticText(targets.FixCommand(t.Provider, t.Account, targets.FixCookieFile(h.cfg, t.Provider)))
			}
			entries = append(entries, dto.ProviderTargetResponse{
				Provider:         t.Provider,
				Account:          t.Account,
				Target:           targets.TargetKey(t.Provider, t.Account),
				DisplayName:      t.DisplayName,
				SupportsAccounts: targets.SupportsAccounts(t.Provider),
				Enabled:          targets.IsProviderEnabled(h.cfg, t.Provider),
				Configured:       t.Configured,
				Status:           statusStr,
				LookbackDays:     t.LookbackDays,
				MaxOrders:        t.MaxOrders,
				Owner:            h.cfg.ResolveOwner(t.Provider, t.Account),
				Detail:           detail,
				FixHint:          fixHint,
			})
		}

		for _, s := range skipped {
			if s.Provider != provider {
				continue
			}
			var statusStr string
			configured := false
			detail := sanitizeDiagnosticText(s.Detail)
			fixHint := ""
			switch s.Reason {
			case targets.SkipDisabled:
				statusStr = "disabled"
				configured = discoveryHasCredentials(s.Provider, disc)
				detail = string(s.Reason)
			case targets.SkipNotConfigured:
				statusStr = "not_configured"
				fixHint = sanitizeDiagnosticText(targets.FixCommand(s.Provider, s.Account, targets.FixCookieFile(h.cfg, s.Provider)))
			default:
				statusStr = "excluded"
				detail = string(s.Reason)
			}
			lookbackDays, maxOrders := targets.ResolveLimits(h.cfg, s.Provider, nil, nil)
			entries = append(entries, dto.ProviderTargetResponse{
				Provider:         s.Provider,
				Account:          s.Account,
				Target:           targets.TargetKey(s.Provider, s.Account),
				DisplayName:      s.DisplayName,
				SupportsAccounts: targets.SupportsAccounts(s.Provider),
				Enabled:          targets.IsProviderEnabled(h.cfg, s.Provider),
				Configured:       configured,
				Status:           statusStr,
				LookbackDays:     lookbackDays,
				MaxOrders:        maxOrders,
				Owner:            h.cfg.ResolveOwner(s.Provider, s.Account),
				Detail:           detail,
				FixHint:          fixHint,
			})
		}
	}

	h.WriteJSON(w, http.StatusOK, dto.ProvidersResponse{
		Providers: entries,
		Count:     len(entries),
	})
}

func discoveryHasCredentials(provider string, disc targets.Discovery) bool {
	switch provider {
	case targets.ProviderCostco:
		return disc.HasCostco
	case targets.ProviderWalmart:
		return disc.HasWalmart
	case targets.ProviderHomeDepot:
		return disc.HasHomeDepot
	case targets.ProviderAmazon:
		return len(disc.AmazonAccounts) > 0
	case targets.ProviderTarget:
		return len(disc.TargetAccounts) > 0
	default:
		return false
	}
}
