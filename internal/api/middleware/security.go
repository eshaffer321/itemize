package middleware

import (
	"errors"
	"io"
	"net/http"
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
