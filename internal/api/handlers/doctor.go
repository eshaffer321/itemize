package handlers

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/middleware"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

const (
	defaultDoctorHTTPTimeout = 10 * time.Second
	minDoctorHTTPTimeout     = 1 * time.Second
	maxDoctorHTTPTimeout     = 15 * time.Second
	doctorRunGrace           = 5 * time.Second
	doctorWriteGrace         = 10 * time.Second
)

// DoctorHandler handles GET /api/doctor diagnostic requests.
type DoctorHandler struct {
	*Base
	cfg          *config.Config
	deps         *doctor.Deps
	effectiveCfg func() *config.Config
}

// NewDoctorHandler creates a doctor handler backed by doctor.Run. When
// effectiveCfg is non-nil and returns a non-nil *config.Config (for example
// owners.Service.EffectiveConfig), it is used in place of static cfg so online
// Monarch owner diagnostics reflect live /api/owners mutations.
func NewDoctorHandler(cfg *config.Config, deps *doctor.Deps, effectiveCfg func() *config.Config) *DoctorHandler {
	return &DoctorHandler{
		Base:         &Base{},
		cfg:          cfg,
		deps:         deps,
		effectiveCfg: effectiveCfg,
	}
}

// Get handles GET /api/doctor. Defaults to offline=true so routine dashboard
// loads never hit external retail/Monarch/LLM APIs unless explicitly requested.
func (h *DoctorHandler) Get(w http.ResponseWriter, r *http.Request) {
	if h.deps == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("doctor diagnostics are not configured"))
		return
	}

	offline, err := ParseStrictBoolParam(r, "offline", true)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid offline parameter: must be a boolean"))
		return
	}

	filter, err := targets.ParseFilter(r.URL.Query().Get("providers"), r.URL.Query().Get("exclude"), true)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}

	timeout, err := parseDoctorTimeout(r.URL.Query().Get("timeout"))
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}

	runCtx, cancel := context.WithTimeout(r.Context(), timeout+doctorRunGrace)
	defer cancel()

	if !offline && !middleware.SetWriteDeadline(w, timeout+doctorWriteGrace) {
		return
	}

	cfg := h.cfg
	if h.effectiveCfg != nil {
		if live := h.effectiveCfg(); live != nil {
			cfg = live
		}
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	report, err := doctor.Run(runCtx, cfg, *h.deps, doctor.Options{
		Filter:  filter,
		Offline: offline,
		Timeout: timeout,
	})
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	checks := make([]dto.DoctorCheckResponse, 0, len(report.Checks))
	for _, c := range report.Checks {
		checks = append(checks, dto.DoctorCheckResponse{
			Group:      c.Group,
			Key:        c.Key,
			Name:       c.Name,
			Status:     string(c.Status),
			Detail:     httpsec.SanitizeDiagnosticText(c.Detail),
			Fix:        httpsec.SanitizeDiagnosticText(c.Fix),
			DurationMs: c.DurationMs,
		})
	}

	resp := dto.DoctorResponse{
		Offline: report.Offline,
		Timeout: report.Timeout,
		Healthy: !report.HasFailures(),
		Checks:  checks,
		Summary: dto.DoctorSummaryResponse{
			OK:      report.Summary.OK,
			Warn:    report.Summary.Warn,
			Failed:  report.Summary.Failed,
			Skipped: report.Summary.Skipped,
		},
	}

	h.WriteJSON(w, http.StatusOK, resp)
}

func parseDoctorTimeout(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultDoctorHTTPTimeout, nil
	}

	if d, err := time.ParseDuration(trimmed); err == nil {
		if d <= 0 {
			return 0, errors.New("invalid timeout parameter: must be positive")
		}
		return clampDoctorTimeout(d), nil
	}

	secs, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
		return 0, errors.New("invalid timeout parameter: must be a positive duration or seconds")
	}
	maxSecs := float64(maxDoctorHTTPTimeout / time.Second)
	if secs >= maxSecs {
		return maxDoctorHTTPTimeout, nil
	}
	return clampDoctorTimeout(time.Duration(secs * float64(time.Second))), nil
}

func clampDoctorTimeout(d time.Duration) time.Duration {
	if d < minDoctorHTTPTimeout {
		return minDoctorHTTPTimeout
	}
	if d > maxDoctorHTTPTimeout {
		return maxDoctorHTTPTimeout
	}
	return d
}
