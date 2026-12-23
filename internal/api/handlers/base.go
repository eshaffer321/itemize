package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const maxJSONRequestBytes = 64 << 10

// MonarchProvider lazily resolves a Monarch client on demand so Monarch-only
// endpoints work without an LLM key and pick up newly connected credentials
// without restarting `itemize serve`.
type MonarchProvider func() (*monarch.Client, error)

// Base provides shared functionality for all handlers.
type Base struct {
	repo storage.Repository
}

// NewBase creates a new base handler with the given repository.
func NewBase(repo storage.Repository) *Base {
	return &Base{repo: repo}
}

// WriteJSON writes a JSON response with the given status code.
func (b *Base) WriteJSON(w http.ResponseWriter, status int, data interface{}) {
	dto.WriteJSON(w, status, data)
}

// WriteError writes an error response with the given status code.
func (b *Base) WriteError(w http.ResponseWriter, status int, err dto.APIError) {
	dto.WriteError(w, status, err)
}

// DecodeJSONBody enforces Content-Type: application/json (415), bounds the
// request body to maxBytes (413), and decodes a single strict JSON value
// (DisallowUnknownFields and trailing-token rejection -> 400). When allowEmpty
// is true, a nil or empty (io.EOF) body succeeds without modifying dst.
func (b *Base) DecodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, allowEmpty bool, dst any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		b.WriteError(w, http.StatusUnsupportedMediaType, dto.UnsupportedMediaTypeError("Content-Type must be application/json"))
		return false
	}
	if r.Body == nil {
		if allowEmpty {
			return true
		}
		b.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid request body"))
		return false
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return true
		}
		b.writeDecodeError(w, err)
		return false
	}

	var extra struct{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		b.writeDecodeError(w, err)
		return false
	}
	return true
}

func (b *Base) writeDecodeError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		b.WriteError(w, http.StatusRequestEntityTooLarge, dto.PayloadTooLargeError("request body too large"))
		return
	}
	b.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid request body"))
}

// ParseIntParam parses an integer query parameter with a default value.
func ParseIntParam(r *http.Request, name string, defaultVal int) int {
	val := r.URL.Query().Get(name)
	if val == "" {
		return defaultVal
	}
	parsed, err := strconv.Atoi(val)
	if err != nil {
		return defaultVal
	}
	return parsed
}

// parsePositiveIntParam parses a positive integer query parameter (>= 1) from q,
// returning defaultVal when absent/blank and clamping to maxVal when maxVal > 0.
func parsePositiveIntParam(q url.Values, name string, defaultVal, maxVal int) (int, error) {
	raw := strings.TrimSpace(q.Get(name))
	if raw == "" {
		return defaultVal, nil
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed < 1 {
		return 0, fmt.Errorf("invalid %s parameter: must be a positive integer", name)
	}
	if maxVal > 0 && parsed > maxVal {
		parsed = maxVal
	}
	return parsed, nil
}

// ParseBoolParam parses a boolean query parameter with a default value.
func ParseBoolParam(r *http.Request, name string, defaultVal bool) bool {
	parsed, err := ParseStrictBoolParam(r, name, defaultVal)
	if err != nil {
		return defaultVal
	}
	return parsed
}

// ParseOptionalBoolParam parses an optional tri-state boolean query parameter.
// It returns (nil, nil) when the parameter is absent or blank, (&val, nil) when
// valid, and (nil, err) when a non-empty value is not a valid boolean.
func ParseOptionalBoolParam(r *http.Request, name string) (*bool, error) {
	val := strings.TrimSpace(r.URL.Query().Get(name))
	if val == "" {
		return nil, nil
	}
	parsed, err := strconv.ParseBool(val)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// ParseStrictBoolParam parses an optional boolean query parameter, returning an
// error if a non-empty value is not a valid boolean.
func ParseStrictBoolParam(r *http.Request, name string, defaultVal bool) (bool, error) {
	parsed, err := ParseOptionalBoolParam(r, name)
	if err != nil {
		return false, err
	}
	if parsed == nil {
		return defaultVal, nil
	}
	return *parsed, nil
}

// resolveMonarchClient resolves a Monarch client from provider, writing the
// standard 503 (unconfigured/unavailable) or 502 monarch_auth_failed error on
// failure.
func (b *Base) resolveMonarchClient(w http.ResponseWriter, provider MonarchProvider) (*monarch.Client, bool) {
	if provider == nil {
		b.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("Monarch is not configured"))
		return nil, false
	}
	mClient, err := provider()
	if err != nil {
		if errors.Is(err, clients.ErrMonarchNotConfigured) {
			b.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("Monarch is not configured"))
			return nil, false
		}
		if clients.IsRawMonarchAuthError(err) {
			b.writeMonarchError(w, err, "")
			return nil, false
		}
		b.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("Monarch client is unavailable"))
		return nil, false
	}
	if mClient == nil {
		b.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("Monarch is not configured"))
		return nil, false
	}
	return mClient, true
}

// writeMonarchError maps an upstream Monarch failure to 502 monarch_auth_failed
// on auth rejection or 502 bad_gateway with a sanitized fallback message.
func (b *Base) writeMonarchError(w http.ResponseWriter, err error, fallbackMessage string) {
	if clients.IsRawMonarchAuthError(err) {
		b.WriteError(w, http.StatusBadGateway, dto.MonarchAuthFailedError(""))
		return
	}
	b.WriteError(w, http.StatusBadGateway, dto.BadGatewayError(fallbackMessage))
}

// handleMonarchError writes the standard 502 response and returns true when err
// represents a Monarch auth, upstream, or request-timeout failure.
func (b *Base) handleMonarchError(w http.ResponseWriter, err error, fallbackMessage string) bool {
	if clients.IsRawMonarchAuthError(err) || errors.Is(err, clients.ErrMonarchUpstream) || errors.Is(err, context.DeadlineExceeded) {
		b.writeMonarchError(w, err, fallbackMessage)
		return true
	}
	return false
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

// resolveEffectiveConfig returns the live config snapshot from live when
// available, falling back to static cfg. Used by handlers that read effective
// household owners without racing on or duplicating fallback logic.
func resolveEffectiveConfig(static *config.Config, live func() *config.Config) *config.Config {
	if live != nil {
		if cfg := live(); cfg != nil {
			return cfg
		}
	}
	return static
}

// flowLifecycle coordinates server-scoped background login flows across HTTP
// handlers: new flows derive from baseCtx, Cancel stops intake and cancels
// active non-committing flows non-blockingly, and wait drains in-flight starts
// bounded by ctx.
type flowLifecycle struct {
	mu         sync.Mutex
	baseCtx    context.Context
	baseCancel context.CancelFunc
	closed     bool
	wg         sync.WaitGroup
}

func newFlowLifecycle() flowLifecycle {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return flowLifecycle{
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
	}
}

func (l *flowLifecycle) begin() (context.Context, bool) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, false
	}
	ctx := l.baseCtx
	l.wg.Add(1)
	l.mu.Unlock()
	return ctx, true
}

func (l *flowLifecycle) done() {
	l.wg.Done()
}

func (l *flowLifecycle) cancel() {
	l.mu.Lock()
	l.closed = true
	cancel := l.baseCancel
	l.baseCancel = nil
	l.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (l *flowLifecycle) wait(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.wg.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
