package middleware

import (
	"net/http"
	"strings"

	"github.com/eshaffer321/itemize/internal/api/dto"
)

// CORSConfig holds CORS configuration.
type CORSConfig struct {
	AllowedOrigins []string
	AllowedMethods []string
	AllowedHeaders []string
	// SameOrigin optionally returns the server's own canonical origin. Matching
	// origins are admitted on state-changing requests without emitting cross-origin
	// CORS response headers.
	SameOrigin func() string
}

// DefaultCORSConfig returns sensible defaults for local development.
func DefaultCORSConfig() CORSConfig {
	return CORSConfig{
		AllowedOrigins: []string{"http://localhost:3000", "http://localhost:5173"},
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders: []string{"Accept", "Authorization", "Content-Type"},
	}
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
			origins := r.Header.Values("Origin")
			origin := ""
			originAllowed := false
			if len(origins) == 1 && origins[0] != "" {
				origin = origins[0]
				originAllowed = allowedOrigins[origin]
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

			if !isSafeMethod(r.Method) {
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
