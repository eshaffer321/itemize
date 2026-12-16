package middleware

import (
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
)

// IsLoopbackRequestHost reports whether an HTTP request Host header value names
// a loopback target in strict RFC 3986 form: host, host:port, [ipv6], or
// [ipv6]:port. Parsing and loopback classification are delegated to httpsec so
// request-host validation and bind-host classification share one implementation.
func IsLoopbackRequestHost(host string) bool {
	hostname, ok := httpsec.ParseStrictHostPort(host)
	return ok && httpsec.IsLoopbackHost(hostname)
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

// AuthLoopbackConfig configures the strict loopback and Referer fallback guard
// mounted on /api/auth/*. Origin and Sec-Fetch-Site enforcement across all
// /api/auth/* methods is handled upstream by CORS.
type AuthLoopbackConfig struct {
	LoopbackBind bool
	// AllowedOrigins must already be normalized via NormalizeAllowedOrigins.
	AllowedOrigins []string
	SameOrigin     func() string
}

// AuthLoopback restricts /api/auth/* requests to loopback server binds, loopback
// client RemoteAddr peers, and loopback Host headers, and enforces a strict
// Referer origin fallback on unsafe methods when Origin is absent. No test
// address exemptions (such as 192.0.2.1 or example.com) are permitted.
func AuthLoopback(cfg AuthLoopbackConfig) func(http.Handler) http.Handler {
	allowedOrigins := make(map[string]bool, len(cfg.AllowedOrigins))
	for _, origin := range cfg.AllowedOrigins {
		if origin != "" {
			allowedOrigins[origin] = true
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !cfg.LoopbackBind {
				dto.WriteError(w, http.StatusForbidden, dto.ForbiddenError("auth endpoints are only available on loopback binds"))
				return
			}
			addr, err := netip.ParseAddrPort(r.RemoteAddr)
			if err != nil || !addr.Addr().Unmap().IsLoopback() {
				dto.WriteError(w, http.StatusForbidden, dto.ForbiddenError("auth endpoints require a loopback client address"))
				return
			}
			if !IsLoopbackRequestHost(r.Host) {
				dto.WriteError(w, http.StatusForbidden, dto.ForbiddenError("host header not allowed"))
				return
			}
			if !isSafeMethod(r.Method) && len(r.Header.Values("Origin")) == 0 {
				if referers := r.Header.Values("Referer"); len(referers) > 0 {
					if len(referers) > 1 {
						dto.WriteError(w, http.StatusForbidden, dto.ForbiddenError("cross-origin request forbidden"))
						return
					}
					refOrigin, ok := refererOrigin(referers[0])
					isSameOrigin := ok && cfg.SameOrigin != nil && refOrigin == cfg.SameOrigin()
					if !ok || (!allowedOrigins[refOrigin] && !isSameOrigin) {
						dto.WriteError(w, http.StatusForbidden, dto.ForbiddenError("cross-origin request forbidden"))
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func refererOrigin(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.User != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	norm, err := normalizeOrigin(u.Scheme + "://" + u.Host)
	if err != nil {
		return "", false
	}
	return norm, true
}

// SetWriteDeadline applies a per-request connection write deadline via
// http.ResponseController. Writers that do not support deadlines (such as
// httptest.ResponseRecorder) are tolerated; any other error writes a 500 JSON
// response and returns false.
func SetWriteDeadline(w http.ResponseWriter, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(d)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		dto.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return false
	}
	return true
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
			if !SetWriteDeadline(w, write) {
				return
			}
			if read > 0 && r.Body != nil && r.Body != http.NoBody {
				rc := http.NewResponseController(w)
				err := rc.SetReadDeadline(time.Now().Add(read))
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
