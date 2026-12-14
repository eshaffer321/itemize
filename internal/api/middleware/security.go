package middleware

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
)

// IsLoopbackRequestHost reports whether an HTTP request Host header value names
// a loopback target in strict RFC 3986 form: host, host:port, [ipv6], or
// [ipv6]:port. Whitespace, control characters, userinfo, paths, zone IDs,
// trailing DNS dots, unbracketed IPv6, and ports outside 1..65535 are rejected
// before delegating hostname classification to httpsec.IsLoopbackHost (which
// trims whitespace and would otherwise be too lenient for request headers).
func IsLoopbackRequestHost(host string) bool {
	if host == "" {
		return false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
		switch c {
		case '@', '/', '\\', '?', '#', '%':
			return false
		}
	}

	var hostname, port string
	hasPort := false
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return false
		}
		hostname = host[1:end]
		if !strings.Contains(hostname, ":") {
			return false // brackets are only valid around IPv6 literals
		}
		rest := host[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return false
			}
			port, hasPort = rest[1:], true
		}
		hostname = "[" + hostname + "]"
	} else {
		switch strings.Count(host, ":") {
		case 0:
			hostname = host
		case 1:
			hostname, port, _ = strings.Cut(host, ":")
			hasPort = true
		default:
			return false // unbracketed IPv6
		}
		if strings.ContainsAny(hostname, "[]") || strings.HasSuffix(hostname, ".") {
			return false
		}
	}
	if hostname == "" || hostname == "[]" {
		return false
	}
	if hasPort && !validPort(port) {
		return false
	}
	return httpsec.IsLoopbackHost(hostname)
}

// validPort reports whether p is a base-10 TCP port in 1..65535.
func validPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	n := 0
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}

// LoopbackHost rejects requests whose Host header is not a loopback target with
// 403 JSON. Mount it only when the server binds a loopback address: it defeats
// DNS rebinding, where a hostile page resolves its own hostname to 127.0.0.1 and
// the browser then sends Host: evil.example:<port>.
func LoopbackHost() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !IsLoopbackRequestHost(r.Host) {
				dto.WriteError(w, http.StatusForbidden, dto.ForbiddenError("host header not allowed"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Deadlines sets per-request connection read and write deadlines through
// http.ResponseController. The http.Server itself runs without ReadTimeout and
// WriteTimeout so future streaming (SSE) routes can run unbounded; ordinary
// routes opt into bounded deadlines with this middleware. Writers that do not
// support deadlines (such as httptest.ResponseRecorder) are tolerated.
func Deadlines(read, write time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			now := time.Now()
			if read > 0 {
				if err := rc.SetReadDeadline(now.Add(read)); err != nil && !errors.Is(err, http.ErrNotSupported) {
					dto.WriteError(w, http.StatusInternalServerError, dto.InternalError())
					return
				}
			}
			if write > 0 {
				if err := rc.SetWriteDeadline(now.Add(write)); err != nil && !errors.Is(err, http.ErrNotSupported) {
					dto.WriteError(w, http.StatusInternalServerError, dto.InternalError())
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
