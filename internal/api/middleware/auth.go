package middleware

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/eshaffer321/itemize/internal/api/dto"
)

// BearerAuth requires a single "Authorization: Bearer <token>" header matching
// token. Both values are hashed with SHA-256 and compared in constant time so
// neither the token contents nor its length leak through timing. Failures get
// 401 JSON with a WWW-Authenticate challenge. Tokens are never accepted from
// query parameters and are never logged.
func BearerAuth(token string) func(http.Handler) http.Handler {
	expected := sha256.Sum256([]byte(token))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			presented, ok := parseBearer(r.Header.Values("Authorization"))
			if !ok {
				unauthorized(w)
				return
			}
			got := sha256.Sum256([]byte(presented))
			if subtle.ConstantTimeCompare(got[:], expected[:]) != 1 {
				unauthorized(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// parseBearer extracts the token from exactly one Authorization header of the
// form "Bearer <token>" (scheme case-insensitive, single ASCII space, token
// without whitespace).
func parseBearer(values []string) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	scheme, tok, found := strings.Cut(values[0], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || tok == "" {
		return "", false
	}
	if strings.ContainsAny(tok, " \t\r\n") {
		return "", false
	}
	return tok, true
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="itemize"`)
	dto.WriteError(w, http.StatusUnauthorized, dto.UnauthorizedError("authentication required"))
}
