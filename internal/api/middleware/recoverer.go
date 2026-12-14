package middleware

import (
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/eshaffer321/itemize/internal/api/dto"
)

// Recoverer recovers from panics in downstream handlers, logs them via slog,
// and returns a structured 500 JSON error when headers have not yet been sent.
func Recoverer(logger *slog.Logger) func(http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rw, ok := w.(*responseWriter)
			if !ok {
				rw = newResponseWriter(w)
			}
			defer func() {
				rvr := recover()
				if rvr == nil {
					return
				}
				if rvr == http.ErrAbortHandler {
					panic(rvr)
				}

				logger.Error("http panic recovered",
					"method", r.Method,
					"path", r.URL.Path,
					"panic", rvr,
					"stack", string(debug.Stack()),
				)

				if !rw.wroteHeader && r.Header.Get("Connection") != "Upgrade" {
					dto.WriteError(rw, http.StatusInternalServerError, dto.InternalError())
				}
			}()

			next.ServeHTTP(rw, r)
		})
	}
}
