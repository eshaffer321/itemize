// Package localprobe discovers locally running OpenAI-compatible LLM servers
// (Ollama and LM Studio) via fast, loopback-only HTTP probes.
//
// Note on API keys: when a user configures a local server via OPENAI_BASE_URL
// while OPENAI_API_KEY is also exported in the shell, openai.Client forwards
// "Authorization: Bearer <OPENAI_API_KEY>". When a local server is saved in
// credentials.Store (credentials.KindLocal) and resolved via
// clients.SelectBackendWithStore / ResolveBackendWithStore, the backend is
// constructed with openai.NewClientWithBaseURL("", baseURL) so an unrelated
// OPENAI_API_KEY is never forwarded to local endpoints.
package localprobe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
)

// Kind identifies a supported local LLM server runtime.
type Kind string

const (
	KindOllama   Kind = "ollama"
	KindLMStudio Kind = "lmstudio"

	// DefaultTimeout is the per-probe HTTP timeout for local server discovery.
	DefaultTimeout = 150 * time.Millisecond

	DefaultOllamaProbeURL   = "http://localhost:11434/api/tags"
	DefaultOllamaBaseURL    = "http://localhost:11434/v1"
	DefaultLMStudioProbeURL = "http://localhost:1234/v1/models"
	DefaultLMStudioBaseURL  = "http://localhost:1234/v1"

	maxProbeBodyBytes = 1 << 20 // 1 MiB
)

// Server describes the discovery result for a single local LLM server.
type Server struct {
	Kind                    Kind
	Name                    string
	ProbeURL                string
	BaseURL                 string
	Models                  []string
	NonCompletionModels     []string
	UnknownCapabilityModels []string
	RecommendedModel        string
	CapabilitiesKnown       bool
	Reachable               bool
	Err                     error
}

// SelectableModels returns discovered models excluding entries explicitly marked
// by the server as non-completion (e.g. embedding-only models).
func (s Server) SelectableModels() []string {
	if !s.CapabilitiesKnown || len(s.NonCompletionModels) == 0 {
		return append([]string(nil), s.Models...)
	}
	out := make([]string, 0, len(s.Models))
	for _, m := range s.Models {
		if !s.IsKnownNonCompletionModel(m) {
			out = append(out, m)
		}
	}
	return out
}

// IsKnownNonCompletionModel reports whether model was explicitly advertised by
// the server without completion capability.
func (s Server) IsKnownNonCompletionModel(model string) bool {
	if !s.CapabilitiesKnown {
		return false
	}
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return false
	}
	for _, m := range s.NonCompletionModels {
		if m == trimmed || (s.Kind == KindOllama && !strings.Contains(trimmed, ":") && m == trimmed+":latest") {
			return true
		}
	}
	return false
}

// HasModelCapabilities reports whether discovery metadata included explicit
// capability entries for model (accounting for Ollama's implicit :latest tag).
func (s Server) HasModelCapabilities(model string) bool {
	if !s.CapabilitiesKnown {
		return false
	}
	return !HasModel(s.Kind, s.UnknownCapabilityModels, model)
}

// CheckCompletionModel checks whether model is confirmed not to support chat
// completion using inline discovery metadata and, for Ollama models without
// known capabilities, probeCaps (defaulting to ProbeOllamaModelCapabilities when
// nil). It returns (true, false) when the model supports completion or cannot be
// ruled out, and (false, viaProbe) when confirmed non-completion.
func (s Server) CheckCompletionModel(
	ctx context.Context,
	kind Kind,
	baseURL, model string,
	opts Options,
	probeCaps func(ctx context.Context, baseURL, model string, opts Options) ([]string, bool),
) (supported bool, viaProbe bool) {
	if !s.Reachable {
		return true, false
	}
	if s.Kind == "" {
		s.Kind = kind
	}
	if s.IsKnownNonCompletionModel(model) {
		return false, false
	}
	if kind == KindOllama && !s.HasModelCapabilities(model) {
		if probeCaps == nil {
			probeCaps = ProbeOllamaModelCapabilities
		}
		if caps, ok := probeCaps(ctx, baseURL, model, opts); ok && !hasCapability(caps, "completion") {
			return false, true
		}
	}
	return true, false
}

// ModelVerifyStatus classifies the outcome of verifying a selected model
// against a local server's native probe and OpenAI-compatible /models list.
type ModelVerifyStatus int

const (
	ModelVerifyOK ModelVerifyStatus = iota
	ModelVerifyUnreachable
	ModelVerifyCompatUnreachable
	ModelVerifyCompatModelsMissing
	ModelVerifyModelNotFound
	ModelVerifyNotCompletion
)

// ModelVerifyInput supplies native and OpenAI-compatible probe results for VerifyModel.
type ModelVerifyInput struct {
	Kind            Kind
	BaseURL         string
	Model           string
	Server          Server
	RequireNative   bool
	CompatReachable bool
	HasCompatModels bool
	CompatModels    []string
	CompatErr       error
	ProbeOpts       Options
	ProbeOllamaCaps func(ctx context.Context, baseURL, model string, opts Options) ([]string, bool)
}

// ModelVerifyResult carries the typed verdict of VerifyModel so CLI and HTTP
// callers share one verification sequence while retaining their own error shapes.
type ModelVerifyResult struct {
	Status       ModelVerifyStatus
	CompatModels []string
	FromCompat   bool
	ViaProbe     bool
	Err          error
}

// CompatEndpointSpec returns the OpenAI-compatible <base_url>/models probe spec
// when it differs from spec.ProbeURL (e.g., Ollama /api/tags vs /v1/models, or
// LM Studio configured with a trailing /models).
func CompatEndpointSpec(spec EndpointSpec) (EndpointSpec, bool) {
	compatProbeURL := strings.TrimRight(spec.BaseURL, "/") + "/models"
	if compatProbeURL == spec.ProbeURL {
		return EndpointSpec{}, false
	}
	return EndpointSpec{
		Kind:     KindLMStudio,
		Name:     spec.Name,
		ProbeURL: compatProbeURL,
		BaseURL:  spec.BaseURL,
	}, true
}

// VerifyModel evaluates reachability, model presence, and chat-completion
// capability across native and OpenAI-compatible /models probe outputs.
func VerifyModel(ctx context.Context, in ModelVerifyInput) ModelVerifyResult {
	if in.RequireNative && !in.Server.Reachable {
		return ModelVerifyResult{Status: ModelVerifyUnreachable, Err: in.Server.Err}
	}
	if !in.CompatReachable {
		return ModelVerifyResult{Status: ModelVerifyCompatUnreachable, Err: in.CompatErr}
	}
	if in.RequireNative && !HasModel(in.Kind, in.Server.Models, in.Model) {
		return ModelVerifyResult{Status: ModelVerifyModelNotFound}
	}
	if supported, viaProbe := in.Server.CheckCompletionModel(ctx, in.Kind, in.BaseURL, in.Model, in.ProbeOpts, in.ProbeOllamaCaps); !supported {
		return ModelVerifyResult{Status: ModelVerifyNotCompletion, ViaProbe: viaProbe}
	}
	if !in.HasCompatModels {
		return ModelVerifyResult{Status: ModelVerifyCompatModelsMissing, Err: in.Server.Err}
	}
	matchKind := KindLMStudio
	if in.Kind == KindOllama && in.Server.Reachable {
		matchKind = KindOllama
	}
	if !HasModel(matchKind, in.CompatModels, in.Model) {
		return ModelVerifyResult{
			Status:       ModelVerifyModelNotFound,
			CompatModels: in.CompatModels,
			FromCompat:   true,
		}
	}
	return ModelVerifyResult{Status: ModelVerifyOK}
}

// EndpointSpec configures a loopback endpoint to probe.
type EndpointSpec struct {
	Kind     Kind
	Name     string
	ProbeURL string
	BaseURL  string
}

// Options customizes Discover and ProbeEndpoint behavior.
type Options struct {
	Timeout    time.Duration
	HTTPClient *http.Client
	Endpoints  []EndpointSpec
}

// DefaultEndpoints returns the canonical loopback discovery targets in
// deterministic display order (Ollama, then LM Studio).
func DefaultEndpoints() []EndpointSpec {
	return []EndpointSpec{
		{
			Kind:     KindOllama,
			Name:     "Ollama",
			ProbeURL: DefaultOllamaProbeURL,
			BaseURL:  DefaultOllamaBaseURL,
		},
		{
			Kind:     KindLMStudio,
			Name:     "LM Studio",
			ProbeURL: DefaultLMStudioProbeURL,
			BaseURL:  DefaultLMStudioBaseURL,
		},
	}
}

// Discover probes all configured (or default) local LLM endpoints concurrently
// and returns results in deterministic endpoint order.
func Discover(ctx context.Context, opts Options) []Server {
	if ctx == nil {
		ctx = context.Background()
	}
	endpoints := opts.Endpoints
	if len(endpoints) == 0 {
		endpoints = DefaultEndpoints()
	}

	results := make([]Server, len(endpoints))
	var wg sync.WaitGroup
	wg.Add(len(endpoints))
	for i, spec := range endpoints {
		go func(idx int, ep EndpointSpec) {
			defer wg.Done()
			results[idx] = ProbeEndpoint(ctx, ep, opts)
		}(i, spec)
	}
	wg.Wait()
	return results
}

// ProbeEndpoint validates that spec targets a loopback address, performs a single
// HTTP GET with redirect refusal and a bounded body read, and parses models.
func ProbeEndpoint(ctx context.Context, spec EndpointSpec, opts Options) Server {
	return probeEndpoint(ctx, spec, opts, nil)
}

func probeEndpoint(ctx context.Context, spec EndpointSpec, opts Options, lookupIP lookupIPFunc) Server {
	srv := Server{
		Kind:     spec.Kind,
		Name:     displayName(spec.Kind, spec.Name),
		ProbeURL: strings.TrimSpace(spec.ProbeURL),
		BaseURL:  strings.TrimSpace(spec.BaseURL),
	}

	if err := ValidateLoopbackURL(srv.ProbeURL, "probe URL"); err != nil {
		srv.Err = err
		return srv
	}
	if srv.BaseURL != "" {
		if err := ValidateLoopbackURL(srv.BaseURL, "base URL"); err != nil {
			srv.Err = err
			return srv
		}
	}

	body, err := fetchProbeBody(ctx, http.MethodGet, srv.ProbeURL, nil, opts, lookupIP)
	if err != nil {
		srv.Err = err
		return srv
	}

	models, nonCompletion, unknownCaps, recommended, capsKnown, err := parseModels(spec.Kind, body)
	if err != nil {
		srv.Err = err
		return srv
	}

	srv.Reachable = true
	srv.Models = models
	srv.NonCompletionModels = nonCompletion
	srv.UnknownCapabilityModels = unknownCaps
	srv.RecommendedModel = recommended
	srv.CapabilitiesKnown = capsKnown
	return srv
}

// ProbeOllamaModelCapabilities queries Ollama's native POST /api/show endpoint
// for model and returns its declared capabilities when present (useful when
// older Ollama releases omit capabilities from /api/tags). Returns (nil, false)
// when capabilities cannot be determined.
func ProbeOllamaModelCapabilities(ctx context.Context, baseURL, model string, opts Options) ([]string, bool) {
	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		return nil, false
	}
	spec, ok := EndpointSpecForBaseURL(KindOllama, baseURL)
	if !ok {
		return nil, false
	}
	showURL := strings.TrimSuffix(spec.ProbeURL, "/api/tags") + "/api/show"
	if err := ValidateLoopbackURL(showURL, "show URL"); err != nil {
		return nil, false
	}

	reqBody, err := json.Marshal(struct {
		Model string `json:"model"`
	}{Model: trimmedModel})
	if err != nil {
		return nil, false
	}

	body, err := fetchProbeBody(ctx, http.MethodPost, showURL, reqBody, opts, nil)
	if err != nil {
		return nil, false
	}

	var parsed struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false
	}
	caps := make([]string, 0, len(parsed.Capabilities))
	for _, rawCap := range parsed.Capabilities {
		if trimmed := strings.ToLower(strings.TrimSpace(rawCap)); trimmed != "" {
			caps = append(caps, trimmed)
		}
	}
	if len(caps) == 0 {
		return nil, false
	}
	return caps, true
}

func fetchProbeBody(
	ctx context.Context,
	method, targetURL string,
	reqBody []byte,
	opts Options,
	lookupIP lookupIPFunc,
) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	client := newProbeHTTPClient(opts.HTTPClient, timeout, lookupIP)
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(probeCtx, method, targetURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("failed to build probe request: %w", httpsec.SanitizeTransportError(err))
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, httpsec.SanitizeTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read probe response: %w", err)
	}
	if len(body) > maxProbeBodyBytes {
		return nil, errors.New("probe response exceeded 1 MiB limit")
	}
	return body, nil
}

// DetectKindFromBaseURL identifies Ollama (:11434) or LM Studio (:1234) when
// baseURL targets a loopback http:// or https:// host.
func DetectKindFromBaseURL(baseURL string) (Kind, bool) {
	u, err := parseLoopbackURL(baseURL)
	if err != nil {
		return "", false
	}
	switch u.Port() {
	case "11434":
		return KindOllama, true
	case "1234":
		return KindLMStudio, true
	default:
		return "", false
	}
}

// EndpointSpecForBaseURL builds an EndpointSpec targeting baseURL for kind,
// returning false if kind is unsupported or baseURL is not a valid loopback URL.
func EndpointSpecForBaseURL(kind Kind, baseURL string) (EndpointSpec, bool) {
	u, err := parseLoopbackURL(baseURL)
	if err != nil {
		return EndpointSpec{}, false
	}
	trimmedEscaped := strings.TrimRight(u.EscapedPath(), "/")
	unescapedBase, err := url.PathUnescape(trimmedEscaped)
	if err != nil {
		return EndpointSpec{}, false
	}
	normalizedBase := url.URL{
		Scheme:  strings.ToLower(u.Scheme),
		Host:    u.Host,
		Path:    unescapedBase,
		RawPath: trimmedEscaped,
	}

	var probeEscaped string
	switch kind {
	case KindOllama:
		basePath := strings.TrimSuffix(trimmedEscaped, "/v1")
		probeEscaped = basePath + "/api/tags"
	case KindLMStudio:
		if strings.HasSuffix(trimmedEscaped, "/models") {
			probeEscaped = trimmedEscaped
		} else {
			probeEscaped = trimmedEscaped + "/models"
		}
	default:
		return EndpointSpec{}, false
	}
	unescapedProbe, err := url.PathUnescape(probeEscaped)
	if err != nil {
		return EndpointSpec{}, false
	}
	probe := url.URL{
		Scheme:  normalizedBase.Scheme,
		Host:    normalizedBase.Host,
		Path:    unescapedProbe,
		RawPath: probeEscaped,
	}
	return EndpointSpec{
		Kind:     kind,
		Name:     displayName(kind, ""),
		ProbeURL: probe.String(),
		BaseURL:  normalizedBase.String(),
	}, true
}

// HasModel reports whether target matches any discovered model name. For Ollama,
// an unqualified target (no ":") also matches "<target>:latest".
func HasModel(kind Kind, models []string, target string) bool {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return false
	}
	for _, m := range models {
		candidate := strings.TrimSpace(m)
		if candidate == "" {
			continue
		}
		if candidate == trimmed {
			return true
		}
		if kind == KindOllama && !strings.Contains(trimmed, ":") && candidate == trimmed+":latest" {
			return true
		}
	}
	return false
}

func displayName(kind Kind, custom string) string {
	if trimmed := strings.TrimSpace(custom); trimmed != "" {
		return trimmed
	}
	switch kind {
	case KindOllama:
		return "Ollama"
	case KindLMStudio:
		return "LM Studio"
	default:
		return string(kind)
	}
}

func parseLoopbackURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") || u.Host == "" {
		return nil, errors.New("must be an http:// or https:// URL with a host")
	}
	if u.User != nil {
		return nil, errors.New("must not include userinfo credentials")
	}
	if !httpsec.IsLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("refusing non-loopback host %q", u.Hostname())
	}
	return u, nil
}

// ValidateLoopbackURL verifies that raw parses cleanly as an http:// or
// https:// URL on a loopback host with no userinfo credentials.
func ValidateLoopbackURL(raw, label string) error {
	if _, err := parseLoopbackURL(raw); err != nil {
		return fmt.Errorf("invalid %s: %w", label, err)
	}
	return nil
}

type lookupIPFunc func(ctx context.Context, host string) ([]net.IPAddr, error)

// NewLoopbackHTTPClient returns an *http.Client that refuses all HTTP redirects
// and pins DNS resolution and socket dialing to loopback addresses.
func NewLoopbackHTTPClient(timeout time.Duration) *http.Client {
	return newProbeHTTPClient(nil, timeout, nil)
}

func newProbeHTTPClient(base *http.Client, timeout time.Duration, lookupIP lookupIPFunc) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Timeout = timeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed for local server requests")
	}
	client.Transport = wrapLoopbackTransport(client.Transport, timeout, lookupIP)
	return &client
}

func wrapLoopbackTransport(base http.RoundTripper, timeout time.Duration, lookupIP lookupIPFunc) http.RoundTripper {
	if base == nil {
		return &http.Transport{
			DialContext:         newLoopbackDialContext(nil, timeout, lookupIP),
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: timeout,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
		}
	}

	if tr, ok := base.(*http.Transport); ok {
		cloned := tr.Clone()
		cloned.DialContext = newLoopbackDialContext(cloned.DialContext, timeout, lookupIP)
		if cloned.DialTLSContext != nil {
			cloned.DialTLSContext = newLoopbackDialContext(cloned.DialTLSContext, timeout, lookupIP)
		} else if cloned.DialTLS != nil { //nolint:staticcheck // Wrap deprecated DialTLS so HTTPS probes cannot bypass loopback check.
			legacyDialTLS := cloned.DialTLS //nolint:staticcheck // Preserve caller's DialTLS inside loopback-checked DialTLSContext.
			cloned.DialTLSContext = newLoopbackDialContext(func(_ context.Context, network, addr string) (net.Conn, error) {
				return legacyDialTLS(network, addr)
			}, timeout, lookupIP)
			cloned.DialTLS = nil //nolint:staticcheck // Clear deprecated DialTLS after migrating to DialTLSContext.
		}
		return cloned
	}

	return &loopbackCheckRoundTripper{
		inner:    base,
		lookupIP: lookupIP,
	}
}

type loopbackCheckRoundTripper struct {
	inner    http.RoundTripper
	lookupIP lookupIPFunc
}

func (rt *loopbackCheckRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("missing request URL")
	}
	if _, err := resolveLoopbackIPs(req.Context(), req.URL.Hostname(), rt.lookupIP); err != nil {
		return nil, err
	}
	return rt.inner.RoundTrip(req)
}

func newLoopbackDialContext(
	origDial func(ctx context.Context, network, addr string) (net.Conn, error),
	timeout time.Duration,
	lookupIP lookupIPFunc,
) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialFn := origDial
	if dialFn == nil {
		dialer := &net.Dialer{
			Timeout: timeout,
			Control: loopbackDialControl,
		}
		dialFn = dialer.DialContext
	}
	return func(dctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address: %w", err)
		}
		ips, err := resolveLoopbackIPs(dctx, host, lookupIP)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, ip := range ips {
			if err := dctx.Err(); err != nil {
				return nil, err
			}
			conn, dialErr := dialFn(dctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

func resolveLoopbackIPs(ctx context.Context, host string, lookupIP lookupIPFunc) ([]net.IP, error) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return nil, errors.New("refusing empty dial host")
	}
	if ip := net.ParseIP(trimmed); ip != nil {
		if !ip.IsLoopback() {
			return nil, fmt.Errorf("refusing non-loopback dial address %q", ip.String())
		}
		return []net.IP{ip}, nil
	}
	if lookupIP == nil {
		lookupIP = net.DefaultResolver.LookupIPAddr
	}
	addrs, err := lookupIP(ctx, trimmed)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no IP addresses resolved for %q", trimmed)
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if a.IP == nil || !a.IP.IsLoopback() {
			return nil, fmt.Errorf("refusing non-loopback resolved address for %q", trimmed)
		}
		ips = append(ips, a.IP)
	}
	return ips, nil
}

func loopbackDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid dial address: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing non-loopback dial address %q", host)
	}
	return nil
}

// ParseOpenAIModels parses the model IDs from an OpenAI-compatible /v1/models
// JSON response body (`{"data":[{"id":"..."}]}`), trimming whitespace, skipping
// blanks, and deduplicating while preserving first-seen order.
func ParseOpenAIModels(body []byte) ([]string, error) {
	return parseOpenAIModels(body, "OpenAI-compatible")
}

func parseOpenAIModels(body []byte, label string) ([]string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("invalid JSON response: %w", err)
	}
	dataRaw, ok := raw["data"]
	if !ok {
		return nil, fmt.Errorf("unexpected %s response: missing data field", label)
	}
	if len(bytes.TrimSpace(dataRaw)) == 0 || bytes.Equal(bytes.TrimSpace(dataRaw), []byte("null")) {
		return nil, nil
	}
	var entries []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(dataRaw, &entries); err != nil {
		return nil, fmt.Errorf("invalid %s data field: %w", label, err)
	}
	out := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func parseModels(kind Kind, body []byte) (models, nonCompletion, unknownCaps []string, recommended string, capsKnown bool, err error) {
	switch kind {
	case KindOllama:
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, nil, nil, "", false, fmt.Errorf("invalid JSON response: %w", err)
		}
		modelsRaw, ok := raw["models"]
		if !ok {
			return nil, nil, nil, "", false, errors.New("unexpected Ollama response: missing models field")
		}
		if len(bytes.TrimSpace(modelsRaw)) == 0 || bytes.Equal(bytes.TrimSpace(modelsRaw), []byte("null")) {
			return nil, nil, nil, "", false, nil
		}
		var entries []struct {
			Name         string   `json:"name"`
			Model        string   `json:"model"`
			Capabilities []string `json:"capabilities"`
		}
		if err := json.Unmarshal(modelsRaw, &entries); err != nil {
			return nil, nil, nil, "", false, fmt.Errorf("invalid Ollama models field: %w", err)
		}
		out := make([]string, 0, len(entries))
		seen := make(map[string]struct{}, len(entries))
		var fallback string
		for _, entry := range entries {
			id := strings.TrimSpace(entry.Name)
			if id == "" {
				id = strings.TrimSpace(entry.Model)
			}
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
			if len(entry.Capabilities) > 0 {
				capsKnown = true
			} else {
				unknownCaps = append(unknownCaps, id)
			}
			switch {
			case hasCapability(entry.Capabilities, "completion"):
				if recommended == "" {
					recommended = id
				}
			case len(entry.Capabilities) == 0 && fallback == "":
				fallback = id
			case len(entry.Capabilities) > 0:
				nonCompletion = append(nonCompletion, id)
			}
		}
		if recommended == "" {
			recommended = fallback
		}
		if !capsKnown {
			unknownCaps = nil
		}
		return out, nonCompletion, unknownCaps, recommended, capsKnown, nil

	case KindLMStudio:
		out, err := parseOpenAIModels(body, "LM Studio")
		if err != nil {
			return nil, nil, nil, "", false, err
		}
		if len(out) > 0 {
			recommended = out[0]
		}
		return out, nil, nil, recommended, false, nil

	default:
		return nil, nil, nil, "", false, fmt.Errorf("unsupported local server kind %q", kind)
	}
}

func hasCapability(caps []string, target string) bool {
	for _, c := range caps {
		if strings.EqualFold(strings.TrimSpace(c), target) {
			return true
		}
	}
	return false
}
