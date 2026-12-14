package middleware

import (
	"errors"
	"io"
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

// parsePort parses a base-10 TCP port in 1..65535 (up to 5 ASCII digits).
func parsePort(p string) (int, bool) {
	if p == "" || len(p) > 5 {
		return 0, false
	}
	n := 0
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	if n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

// validPort reports whether p is a base-10 TCP port in 1..65535.
func validPort(p string) bool {
	_, ok := parsePort(p)
	return ok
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

// Deadlines sets per-request connection deadlines through
// http.ResponseController. The http.Server itself runs without ReadTimeout and
// WriteTimeout so future streaming (SSE) routes can run unbounded; ordinary
// routes opt into bounded deadlines with this middleware. Writers that do not
// support deadlines (such as httptest.ResponseRecorder) are tolerated.
//
// The read deadline bounds request-body reads only. It is skipped for bodyless
// requests and cleared once the body hits EOF, because net/http starts a
// background connection read after the body is consumed: a read deadline still
// armed then would fire mid-handler and cancel r.Context(), which is exactly
// the server-wide ReadTimeout failure this middleware exists to avoid.
func Deadlines(read, write time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			now := time.Now()
			if write > 0 {
				if err := rc.SetWriteDeadline(now.Add(write)); err != nil && !errors.Is(err, http.ErrNotSupported) {
					dto.WriteError(w, http.StatusInternalServerError, dto.InternalError())
					return
				}
			}
			if read > 0 && r.Body != nil && r.Body != http.NoBody {
				err := rc.SetReadDeadline(now.Add(read))
				switch {
				case err == nil:
					r.Body = &deadlineBody{ReadCloser: r.Body, rc: rc}
				case !errors.Is(err, http.ErrNotSupported):
					dto.WriteError(w, http.StatusInternalServerError, dto.InternalError())
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// deadlineBody clears the connection read deadline once the request body is
// fully read, so the deadline never outlives the body read. It stays armed on
// non-EOF read errors and until the underlying Close returns, because net/http's
// body Close drains unread bytes and that drain must stay bounded.
type deadlineBody struct {
	io.ReadCloser
	rc      *http.ResponseController
	cleared bool
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.clear()
	}
	return n, err
}

func (b *deadlineBody) Close() error {
	err := b.ReadCloser.Close()
	b.clear()
	return err
}

func (b *deadlineBody) clear() {
	if !b.cleared {
		b.cleared = true
		_ = b.rc.SetReadDeadline(time.Time{})
	}
}
