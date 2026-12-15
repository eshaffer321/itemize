package middleware

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
)

// ErrInvalidOrigin is returned by NormalizeAllowedOrigins for an origin that is
// not a plain scheme://host[:port] value.
var ErrInvalidOrigin = errors.New("invalid allowed origin")

// DefaultAllowedOrigins returns the built-in local development UI origins. It
// returns a fresh slice on each call so callers cannot mutate a shared default.
func DefaultAllowedOrigins() []string {
	return []string{"http://localhost:3000", "http://localhost:5173"}
}

// CORSConfig holds CORS configuration.
type CORSConfig struct {
	// AllowedOrigins must already be normalized (see NormalizeAllowedOrigins);
	// request Origin values are compared exactly.
	AllowedOrigins []string
	AllowedMethods []string
	AllowedHeaders []string
	// SameOrigin optionally returns the server's own canonical origin. Matching
	// origins are admitted on state-changing requests without emitting cross-origin
	// CORS response headers.
	SameOrigin func() string
	// RouteExists optionally reports whether any non-OPTIONS route matches the
	// request path. When it returns false, OPTIONS requests fall through to the
	// router (404, or 401 behind auth) instead of a CORS 204 with allow headers.
	RouteExists func(r *http.Request) bool
	// RequireSameSiteOrigin optionally flags safe-method requests (such as
	// GET /api/doctor?offline=false) that trigger upstream probes or credential
	// refreshes so they pass the same Origin / Fetch Metadata check as unsafe methods.
	RequireSameSiteOrigin func(r *http.Request) bool
}

// DefaultCORSConfig returns sensible defaults for local development.
func DefaultCORSConfig() CORSConfig {
	return CORSConfig{
		AllowedOrigins: DefaultAllowedOrigins(),
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders: []string{"Accept", "Authorization", "Content-Type"},
	}
}

var originSchemePattern = regexp.MustCompile(`^[a-z][a-z0-9+.-]*$`)

// NormalizeAllowedOrigins validates and canonicalizes configured CORS origins.
// Each entry must be scheme://host[:port] (http, https, or a custom desktop or
// mobile scheme such as tauri:// or wails://) with no userinfo, path, query, or
// fragment. Wildcards and "null" are rejected. Scheme and host are lowercased,
// default ports (:80 for http, :443 for https) are stripped, blank entries are
// skipped, and duplicates are removed. A non-nil input always yields a non-nil
// result so an explicit empty list stays distinguishable from "unset".
func NormalizeAllowedOrigins(origins []string) ([]string, error) {
	if origins == nil {
		return nil, nil
	}
	out := make([]string, 0, len(origins))
	seen := make(map[string]bool, len(origins))
	for _, raw := range origins {
		o := strings.TrimSpace(raw)
		if o == "" {
			continue
		}
		norm, err := normalizeOrigin(o)
		if err != nil {
			return nil, err
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out, nil
}

func normalizeOrigin(o string) (string, error) {
	invalid := func(reason string) error {
		return fmt.Errorf("%w %q: %s", ErrInvalidOrigin, o, reason)
	}
	if strings.Contains(o, "*") {
		return "", invalid("wildcards are not allowed")
	}
	if strings.EqualFold(o, "null") {
		return "", invalid(`"null" is not allowed`)
	}
	for i := 0; i < len(o); i++ {
		if o[i] <= 0x20 || o[i] >= 0x7f {
			return "", invalid("must not contain whitespace, control, or non-ASCII characters")
		}
	}
	if strings.ContainsAny(o, "?#") {
		return "", invalid("must not contain a query or fragment")
	}
	if strings.ContainsAny(o, `%\`) {
		return "", invalid("must not contain percent-encoding or backslashes")
	}
	u, err := url.Parse(o)
	if err != nil {
		return "", invalid("not a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if !originSchemePattern.MatchString(scheme) || u.Opaque != "" {
		return "", invalid("must be scheme://host[:port]")
	}
	if u.User != nil {
		return "", invalid("must not contain userinfo")
	}
	if u.Path != "" || u.RawPath != "" {
		return "", invalid("must not contain a path (including a trailing slash)")
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return "", invalid("missing host")
	}
	if strings.HasPrefix(u.Host, "[") {
		addr, addrErr := netip.ParseAddr(hostname)
		if addrErr != nil || !addr.Is6() {
			return "", invalid("bracketed host must be a valid IPv6 literal")
		}
	}
	port := u.Port()
	if strings.HasSuffix(u.Host, ":") {
		return "", invalid("port must be 1-65535")
	}
	var portNum int
	if port != "" {
		var ok bool
		portNum, ok = httpsec.ParsePort(port)
		if !ok {
			return "", invalid("port must be 1-65535")
		}
	}
	return httpsec.CanonicalOrigin(scheme, hostname, portNum, false), nil
}

// CORS handles CORS headers and blocks state-changing requests (methods other
// than GET, HEAD, OPTIONS) from disallowed origins or cross-site fetch metadata.
func CORS(cfg CORSConfig) func(http.Handler) http.Handler {
	allowedOrigins := make(map[string]bool, len(cfg.AllowedOrigins))
	for _, origin := range cfg.AllowedOrigins {
		if origin != "" {
			allowedOrigins[origin] = true
		}
	}

	methods := strings.Join(cfg.AllowedMethods, ", ")
	headers := strings.Join(cfg.AllowedHeaders, ", ")

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(allowedOrigins) > 0 {
				// Responses differ by Origin whenever an allowlist exists, so shared
				// caches must key on it. Add (never Set) preserves existing values.
				w.Header().Add("Vary", "Origin")
			}

			origins := r.Header.Values("Origin")
			origin := ""
			originAllowed := false
			if len(origins) == 1 && origins[0] != "" {
				origin = origins[0]
				originAllowed = allowedOrigins[origin]
			}

			if r.Method == http.MethodOptions && cfg.RouteExists != nil && !cfg.RouteExists(r) {
				next.ServeHTTP(w, r)
				return
			}

			if originAllowed {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Methods", methods)
				w.Header().Set("Access-Control-Allow-Headers", headers)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			if !isSafeMethod(r.Method) || (cfg.RequireSameSiteOrigin != nil && cfg.RequireSameSiteOrigin(r)) {
				isSameOrigin := origin != "" && cfg.SameOrigin != nil && origin == cfg.SameOrigin()
				if len(origins) > 1 || (len(origins) == 1 && !originAllowed && !isSameOrigin) {
					dto.WriteError(w, http.StatusForbidden, dto.ForbiddenError("cross-origin request forbidden"))
					return
				}
				// Allowlisted origins (e.g. localhost dev UI talking to 127.0.0.1) may
				// carry Sec-Fetch-Site: cross-site, so only enforce Sec-Fetch-Site when
				// Origin is absent.
				if len(origins) == 0 {
					fetchSites := r.Header.Values("Sec-Fetch-Site")
					if len(fetchSites) > 1 || (len(fetchSites) == 1 && !isAllowedFetchSite(fetchSites[0])) {
						dto.WriteError(w, http.StatusForbidden, dto.ForbiddenError("cross-origin request forbidden"))
						return
					}
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}

func isSafeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func isAllowedFetchSite(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "", "same-origin", "none":
		return true
	default:
		return false
	}
}
