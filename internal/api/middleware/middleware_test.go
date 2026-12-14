package middleware_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/middleware"
)

func TestLogging(t *testing.T) {
	type logEntry struct {
		Level      string `json:"level"`
		Msg        string `json:"msg"`
		Method     string `json:"method"`
		Path       string `json:"path"`
		Status     int    `json:"status"`
		DurationMs *int64 `json:"duration_ms"`
		RemoteAddr string `json:"remote_addr"`
	}

	tests := []struct {
		name       string
		method     string
		path       string
		handler    http.HandlerFunc
		wantStatus int
		wantBody   string
	}{
		{
			name:   "explicit 200 logs request and passes body through",
			method: http.MethodGet,
			path:   "/test",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("OK"))
			},
			wantStatus: http.StatusOK,
			wantBody:   "OK",
		},
		{
			name:   "captures non-200 status codes",
			method: http.MethodPost,
			path:   "/notfound",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name:   "implicit 200 when handler writes body without WriteHeader",
			method: http.MethodGet,
			path:   "/implicit",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("hello"))
			},
			wantStatus: http.StatusOK,
			wantBody:   "hello",
		},
		{
			name:       "implicit 200 when handler returns without writing",
			method:     http.MethodGet,
			path:       "/empty",
			handler:    func(w http.ResponseWriter, r *http.Request) {},
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, nil))
			wrapped := middleware.Logging(logger)(tc.handler)

			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()

			wrapped.ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantBody, rec.Body.String())

			raw := strings.TrimSpace(buf.String())
			require.NotEmpty(t, raw)
			lines := strings.Split(raw, "\n")
			require.Len(t, lines, 1)

			var entry logEntry
			require.NoError(t, json.Unmarshal([]byte(lines[0]), &entry))
			assert.Equal(t, "INFO", entry.Level)
			assert.Equal(t, "http request", entry.Msg)
			assert.Equal(t, tc.method, entry.Method)
			assert.Equal(t, tc.path, entry.Path)
			assert.Equal(t, tc.wantStatus, entry.Status)
			require.NotNil(t, entry.DurationMs)
			assert.GreaterOrEqual(t, *entry.DurationMs, int64(0))
			assert.NotEmpty(t, entry.RemoteAddr)
			assert.Equal(t, req.RemoteAddr, entry.RemoteAddr)
		})
	}
}

func TestCORS(t *testing.T) {
	cfg := middleware.CORSConfig{
		AllowedOrigins: []string{"http://localhost:3000"},
		AllowedMethods: []string{"GET", "POST"},
		AllowedHeaders: []string{"Content-Type"},
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	wrapped := middleware.CORS(cfg)(handler)

	t.Run("sets CORS headers for allowed origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()

		wrapped.ServeHTTP(rec, req)

		assert.Equal(t, "http://localhost:3000", rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "GET, POST", rec.Header().Get("Access-Control-Allow-Methods"))
		assert.Equal(t, "Content-Type", rec.Header().Get("Access-Control-Allow-Headers"))
	})

	t.Run("does not set CORS headers for disallowed origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set("Origin", "http://evil.com")
		rec := httptest.NewRecorder()

		wrapped.ServeHTTP(rec, req)

		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("handles OPTIONS preflight request", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/test", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()

		wrapped.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, "http://localhost:3000", rec.Header().Get("Access-Control-Allow-Origin"))
	})
}

func TestDefaultCORSConfig(t *testing.T) {
	cfg := middleware.DefaultCORSConfig()

	assert.Contains(t, cfg.AllowedOrigins, "http://localhost:3000")
	assert.Contains(t, cfg.AllowedMethods, "GET")
	assert.Contains(t, cfg.AllowedHeaders, "Content-Type")
}

func TestCORS_StateChangingCrossOriginProtection(t *testing.T) {
	cfg := middleware.CORSConfig{
		AllowedOrigins: []string{"http://localhost:3000"},
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders: []string{"Content-Type"},
	}

	t.Run("rejects unsafe methods from disallowed or cross-site sources before handler runs", func(t *testing.T) {
		tests := []struct {
			name         string
			method       string
			origins      []string
			secFetchSite []string
		}{
			{
				name:    "POST with disallowed Origin",
				method:  http.MethodPost,
				origins: []string{"https://evil.example"},
			},
			{
				name:    "PUT with disallowed Origin",
				method:  http.MethodPut,
				origins: []string{"https://evil.example"},
			},
			{
				name:    "PATCH with disallowed Origin",
				method:  http.MethodPatch,
				origins: []string{"https://evil.example"},
			},
			{
				name:    "DELETE with disallowed Origin",
				method:  http.MethodDelete,
				origins: []string{"https://evil.example"},
			},
			{
				name:    "POST with null Origin",
				method:  http.MethodPost,
				origins: []string{"null"},
			},
			{
				name:    "POST with empty Origin header",
				method:  http.MethodPost,
				origins: []string{""},
			},
			{
				name:    "POST with multiple Origin headers including allowed one",
				method:  http.MethodPost,
				origins: []string{"http://localhost:3000", "https://evil.example"},
			},
			{
				name:         "POST with disallowed Origin even when Sec-Fetch-Site claims same-origin",
				method:       http.MethodPost,
				origins:      []string{"https://evil.example"},
				secFetchSite: []string{"same-origin"},
			},
			{
				name:         "POST without Origin and Sec-Fetch-Site cross-site",
				method:       http.MethodPost,
				secFetchSite: []string{"cross-site"},
			},
			{
				name:         "DELETE without Origin and Sec-Fetch-Site cross-site",
				method:       http.MethodDelete,
				secFetchSite: []string{"cross-site"},
			},
			{
				name:         "POST without Origin and Sec-Fetch-Site same-site",
				method:       http.MethodPost,
				secFetchSite: []string{"same-site"},
			},
			{
				name:         "POST without Origin and multiple Sec-Fetch-Site headers",
				method:       http.MethodPost,
				secFetchSite: []string{"same-origin", "cross-site"},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				called := false
				wrapped := middleware.CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					called = true
					w.WriteHeader(http.StatusOK)
				}))

				req := httptest.NewRequest(tc.method, "/api/sync", nil)
				for _, o := range tc.origins {
					req.Header.Add("Origin", o)
				}
				for _, sfs := range tc.secFetchSite {
					req.Header.Add("Sec-Fetch-Site", sfs)
				}
				rec := httptest.NewRecorder()

				wrapped.ServeHTTP(rec, req)

				assert.False(t, called, "next handler must not execute on rejected cross-origin request")
				assert.Equal(t, http.StatusForbidden, rec.Code)
				assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))

				var apiErr dto.APIError
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
				assert.Equal(t, dto.ErrCodeForbidden, apiErr.Code)
				assert.NotEmpty(t, apiErr.Message)
			})
		}
	})

	t.Run("allows unsafe methods from non-browser clients and allowlisted origins", func(t *testing.T) {
		tests := []struct {
			name         string
			method       string
			origin       string
			secFetchSite string
			wantACAO     string
		}{
			{
				name:   "POST without Origin or Sec-Fetch-Site (non-browser client)",
				method: http.MethodPost,
			},
			{
				name:   "DELETE without Origin or Sec-Fetch-Site (non-browser client)",
				method: http.MethodDelete,
			},
			{
				name:         "POST without Origin and Sec-Fetch-Site same-origin",
				method:       http.MethodPost,
				secFetchSite: "same-origin",
			},
			{
				name:         "POST without Origin and Sec-Fetch-Site none",
				method:       http.MethodPost,
				secFetchSite: "none",
			},
			{
				name:     "POST from allowlisted Origin",
				method:   http.MethodPost,
				origin:   "http://localhost:3000",
				wantACAO: "http://localhost:3000",
			},
			{
				name:         "POST from allowlisted dev Origin with Sec-Fetch-Site cross-site (localhost -> 127.0.0.1)",
				method:       http.MethodPost,
				origin:       "http://localhost:3000",
				secFetchSite: "cross-site",
				wantACAO:     "http://localhost:3000",
			},
			{
				name:     "DELETE from allowlisted Origin",
				method:   http.MethodDelete,
				origin:   "http://localhost:3000",
				wantACAO: "http://localhost:3000",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				called := false
				wrapped := middleware.CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					called = true
					w.WriteHeader(http.StatusAccepted)
				}))

				req := httptest.NewRequest(tc.method, "/api/sync", nil)
				if tc.origin != "" {
					req.Header.Set("Origin", tc.origin)
				}
				if tc.secFetchSite != "" {
					req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
				}
				rec := httptest.NewRecorder()

				wrapped.ServeHTTP(rec, req)

				assert.True(t, called)
				assert.Equal(t, http.StatusAccepted, rec.Code)
				assert.Equal(t, tc.wantACAO, rec.Header().Get("Access-Control-Allow-Origin"))
			})
		}
	})

	t.Run("safe methods with disallowed origin still omit ACAO without returning 403", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			called := false
			wrapped := middleware.CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(method, "/api/orders", nil)
			req.Header.Set("Origin", "https://evil.example")
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			rec := httptest.NewRecorder()

			wrapped.ServeHTTP(rec, req)

			assert.True(t, called)
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
		}
	})

	t.Run("admits SameOrigin on unsafe methods without emitting cross-origin CORS headers", func(t *testing.T) {
		sameOriginCfg := cfg
		sameOriginCfg.SameOrigin = func() string { return "http://127.0.0.1:8085" }

		called := false
		wrapped := middleware.CORS(sameOriginCfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusAccepted)
		}))

		req := httptest.NewRequest(http.MethodPost, "/api/sync", nil)
		req.Header.Set("Origin", "http://127.0.0.1:8085")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()

		wrapped.ServeHTTP(rec, req)

		assert.True(t, called)
		assert.Equal(t, http.StatusAccepted, rec.Code)
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	})
}

func TestRecoverer(t *testing.T) {
	t.Run("recovers panic, writes 500 JSON without leaking details, and logs ERROR + Logging status=500", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))

		panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("secret-boom-details")
		})

		stack := middleware.Logging(logger)(middleware.Recoverer(logger)(panicking))
		req := httptest.NewRequest(http.MethodGet, "/boom", nil)
		rec := httptest.NewRecorder()

		stack.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		assert.NotContains(t, rec.Body.String(), "secret-boom-details")
		assert.NotContains(t, rec.Body.String(), "goroutine")

		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeInternalError, apiErr.Code)

		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		require.Len(t, lines, 2)

		var panicLog struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
			Panic string `json:"panic"`
			Stack string `json:"stack"`
		}
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &panicLog))
		assert.Equal(t, "ERROR", panicLog.Level)
		assert.Equal(t, "http panic recovered", panicLog.Msg)
		assert.Equal(t, "secret-boom-details", panicLog.Panic)
		assert.NotEmpty(t, panicLog.Stack)

		var accessLog struct {
			Level  string `json:"level"`
			Msg    string `json:"msg"`
			Status int    `json:"status"`
		}
		require.NoError(t, json.Unmarshal([]byte(lines[1]), &accessLog))
		assert.Equal(t, "INFO", accessLog.Level)
		assert.Equal(t, 500, accessLog.Status)
	})

	t.Run("re-panics http.ErrAbortHandler untouched without logging or writing", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))

		h := middleware.Recoverer(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler)
		}))

		req := httptest.NewRequest(http.MethodGet, "/abort", nil)
		rec := httptest.NewRecorder()

		assert.PanicsWithValue(t, http.ErrAbortHandler, func() {
			h.ServeHTTP(rec, req)
		})
		assert.Empty(t, buf.String())
		assert.Empty(t, rec.Body.String())
	})

	t.Run("does not append JSON error if headers/body already committed", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))

		h := middleware.Recoverer(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial-ok"))
			panic("late-panic")
		}))

		req := httptest.NewRequest(http.MethodGet, "/partial", nil)
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "partial-ok", rec.Body.String())
		assert.Contains(t, buf.String(), "http panic recovered")
	})

	t.Run("supports nil logger and Unwrap via http.ResponseController", func(t *testing.T) {
		h := middleware.Logging(slog.Default())(middleware.Recoverer(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			require.NoError(t, rc.Flush())
			_, _ = w.Write([]byte("flushed"))
		})))

		req := httptest.NewRequest(http.MethodGet, "/flush", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, rec.Flushed)
	})

	t.Run("does not write 500 JSON when panic occurs after ResponseController.Flush", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))

		h := middleware.Recoverer(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, http.NewResponseController(w).Flush())
			panic("post-flush-panic")
		}))

		req := httptest.NewRequest(http.MethodGet, "/flush-panic", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, rec.Flushed)
		assert.Empty(t, rec.Body.String())
		assert.Contains(t, buf.String(), "http panic recovered")
	})

	t.Run("writes 500 JSON if panic occurs after 103 Early Hints", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))

		srv := httptest.NewServer(middleware.Recoverer(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			panic("after-early-hints")
		})))
		defer srv.Close()

		resp, err := srv.Client().Get(srv.URL)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeInternalError, apiErr.Code)
		assert.Contains(t, buf.String(), "http panic recovered")
	})

	t.Run("suppresses 500 JSON on Connection: Upgrade and on 101 Switching Protocols", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))

		h := middleware.Recoverer(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("upgrade-panic")
		}))
		req := httptest.NewRequest(http.MethodGet, "/ws", nil)
		req.Header.Set("Connection", "Upgrade")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Empty(t, rec.Body.String())
		assert.Contains(t, buf.String(), "http panic recovered")

		buf.Reset()
		h101 := middleware.Recoverer(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusSwitchingProtocols)
			panic("switching-panic")
		}))
		rec101 := httptest.NewRecorder()
		h101.ServeHTTP(rec101, httptest.NewRequest(http.MethodGet, "/ws", nil))

		assert.Equal(t, http.StatusSwitchingProtocols, rec101.Code)
		assert.Empty(t, rec101.Body.String())
		assert.Contains(t, buf.String(), "http panic recovered")
	})
}
