// Package httpsec provides shared URL validation, loopback detection,
// redirect safety enforcement, endpoint redaction, and transport error
// sanitization for HTTP-backed adapters.
package httpsec

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// InvalidEndpointPlaceholder is returned by FormatEndpoint for non-empty URLs
// that cannot be parsed into a valid scheme + host endpoint.
const InvalidEndpointPlaceholder = "<invalid endpoint>"

// EndpointOptions controls cleartext HTTP validation and error phrasing for
// SecureEndpointURL.
type EndpointOptions struct {
	// Label describes the URL setting in validation errors (e.g. "OPENAI_BASE_URL").
	Label string
	// SecretLabel describes the credential in cleartext rejection errors (e.g. "OPENAI_API_KEY").
	SecretLabel string
	// HasSecret indicates requests to this endpoint carry credentials.
	HasSecret bool
	// DisallowRemoteHTTP rejects non-loopback http:// endpoints even when
	// HasSecret is false and the URL carries no userinfo or query string.
	DisallowRemoteHTTP bool
}

// IsLoopbackHost reports whether host is "localhost" or a loopback IP literal,
// including bracketed IPv6 literals ([::1]) and IPv4-mapped IPv6 addresses
// (::ffff:127.0.0.1).
func IsLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if len(h) >= 2 && strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.Unmap().IsLoopback()
}

// NewSafeClient returns an *http.Client with timeout and safe redirect enforcement.
func NewSafeClient(timeout time.Duration, provider string, credentialed bool) *http.Client {
	return WrapSafeClient(nil, timeout, provider, credentialed)
}

// WrapSafeClient returns a shallow copy of base (or a new client with
// fallbackTimeout when base is nil) whose CheckRedirect enforces safe redirect
// rules ahead of any caller-supplied CheckRedirect. When base is non-nil,
// base.Timeout and base.Transport are preserved untouched.
func WrapSafeClient(base *http.Client, fallbackTimeout time.Duration, provider string, credentialed bool) *http.Client {
	var copied http.Client
	if base != nil {
		copied = *base
	} else {
		copied.Timeout = fallbackTimeout
	}
	origCheck := copied.CheckRedirect
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := CheckSafeRedirect(provider, credentialed, req, via); err != nil {
			return err
		}
		if origCheck != nil {
			return origCheck(req, via)
		}
		return nil
	}
	return &copied
}

// CheckSafeRedirect enforces redirect hygiene for HTTP adapter clients:
// caps redirect chains at 10 hops, strips Referer, blocks all HTTPS->non-HTTPS
// downgrades, and blocks cross-origin redirects when credentialed is true or
// any request carries Authorization, x-api-key, or URL userinfo.
func CheckSafeRedirect(provider string, credentialed bool, req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("redirect request URL is nil")
	}
	if req.Header != nil {
		// Strip Referer so query parameters on custom base URLs cannot leak across hops.
		req.Header.Del("Referer")
	}
	if len(via) == 0 {
		return nil
	}

	hasCreds := credentialed || hasRequestCredentials(via, req)
	reqDesc := "request"
	if label := strings.TrimSpace(provider); label != "" {
		reqDesc = label + " request"
	}

	prev := via[len(via)-1]
	if prev != nil && prev.URL != nil &&
		strings.EqualFold(prev.URL.Scheme, "https") &&
		!strings.EqualFold(req.URL.Scheme, "https") {
		if hasCreds {
			return fmt.Errorf("refusing to redirect credential-bearing %s from https to non-https", reqDesc)
		}
		return fmt.Errorf("refusing to redirect %s from https to non-https", reqDesc)
	}
	if hasCreds && (via[0] == nil || !sameOrigin(via[0].URL, req.URL)) {
		return fmt.Errorf("refusing to redirect credential-bearing %s to a different origin", reqDesc)
	}
	return nil
}

// SecureEndpointURL validates rawBaseURL as an http:// or https:// URL with a
// host, blocks non-loopback cleartext http:// URLs according to opts, appends
// pathSuffix while preserving percent-encoded path segments, and strips
// fragments. Errors never echo raw URLs or credentials.
func SecureEndpointURL(rawBaseURL, pathSuffix string, opts EndpointOptions) (string, error) {
	label := strings.TrimSpace(opts.Label)
	if label == "" {
		label = "endpoint URL"
	}
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || u.Host == "" || strings.TrimSpace(u.Hostname()) == "" {
		return "", fmt.Errorf("invalid %s: must be an http:// or https:// URL with a host", label)
	}
	if strings.EqualFold(u.Scheme, "http") && !IsLoopbackHost(u.Hostname()) {
		if opts.HasSecret {
			secret := strings.TrimSpace(opts.SecretLabel)
			if secret == "" {
				secret = "credentials"
			}
			return "", fmt.Errorf("invalid %s: refusing to send %s over unencrypted http:// — use https://", label, secret)
		}
		if u.User != nil || u.RawQuery != "" {
			return "", fmt.Errorf("invalid %s: refusing to send credentials or query parameters over unencrypted http:// — use https:// for remote endpoints", label)
		}
		if opts.DisallowRemoteHTTP {
			return "", fmt.Errorf("invalid %s: refusing to connect over unencrypted http:// — use https://", label)
		}
	}

	u.Scheme = strings.ToLower(u.Scheme)
	escapedBase := strings.TrimRight(u.EscapedPath(), "/")
	if unescapedBase, unescapeErr := url.PathUnescape(escapedBase); unescapeErr == nil {
		u.Path = unescapedBase + pathSuffix
		u.RawPath = escapedBase + pathSuffix
	} else {
		u.Path = strings.TrimRight(u.Path, "/") + pathSuffix
		u.RawPath = ""
	}
	u.Fragment = ""
	return u.String(), nil
}

// FormatEndpoint returns a sanitized URL string (scheme, host, and trimmed path
// without userinfo, query parameters, or fragments) suitable for diagnostic
// output. Empty inputs return ""; invalid non-empty URLs return
// InvalidEndpointPlaceholder.
func FormatEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" || strings.TrimSpace(u.Hostname()) == "" {
		return InvalidEndpointPlaceholder
	}
	cleaned := url.URL{
		Scheme: strings.ToLower(u.Scheme),
		Host:   u.Host,
		Path:   strings.TrimRight(u.Path, "/"),
	}
	return cleaned.String()
}

// SanitizeTransportError scrubs credentials, query parameters, fragments, and
// raw redirect Location headers from *url.Error transport errors recursively
// while preserving timeout, cancellation, and typed network errors.
func SanitizeTransportError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		inner := sanitizeInnerTransportError(urlErr.Err)
		cleanedURL := ""
		if urlErr.URL != "" {
			cleanedURL = "<redacted>"
			if parsed, parseErr := url.Parse(urlErr.URL); parseErr == nil && parsed.Scheme != "" && parsed.Host != "" {
				cleaned := url.URL{
					Scheme: strings.ToLower(parsed.Scheme),
					Host:   parsed.Host,
					Path:   parsed.Path,
				}
				cleanedURL = cleaned.String()
			}
		}
		return &url.Error{
			Op:  urlErr.Op,
			URL: cleanedURL,
			Err: inner,
		}
	}
	return sanitizeInnerTransportError(err)
}

func sanitizeInnerTransportError(err error) error {
	if err == nil {
		return nil
	}
	var nested *url.Error
	if errors.As(err, &nested) {
		return SanitizeTransportError(nested)
	}
	// Preserve timeout/cancellation and typed network errors, while scrubbing
	// raw redirect Location headers that may carry query credentials.
	if strings.Contains(strings.ToLower(err.Error()), "location header") {
		return errors.New("invalid redirect Location header")
	}
	return err
}

func hasRequestCredentials(via []*http.Request, next *http.Request) bool {
	if requestHasCredentials(next) {
		return true
	}
	for _, r := range via {
		if requestHasCredentials(r) {
			return true
		}
	}
	return false
}

func requestHasCredentials(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.URL != nil && r.URL.User != nil {
		return true
	}
	for k, vals := range r.Header {
		if !strings.EqualFold(k, "Authorization") && !strings.EqualFold(k, "x-api-key") {
			continue
		}
		for _, v := range vals {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		normalizedPort(a) == normalizedPort(b)
}

func normalizedPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}
