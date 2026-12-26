package middleware_test

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/middleware"
)

func TestIsLoopbackRequestHost(t *testing.T) {
	accept := []string{
		"127.0.0.1", "127.0.0.1:8080", "127.1.2.3:1", "localhost", "LOCALHOST:65535",
		"[::1]", "[::1]:8080", "[::ffff:127.0.0.1]:80",
	}
	for _, h := range accept {
		assert.True(t, middleware.IsLoopbackRequestHost(h), "should accept %q", h)
	}

	reject := []string{
		"", " ", "127.0.0.1 ", " 127.0.0.1", "127.0.0.1\t", "local host", "127.0.0.1\x00",
		"localhost.", "localhost.:8080", "::1", "::1:8080", "127.0.0.1:0", "127.0.0.1:99999",
		"127.0.0.1:", "127.0.0.1:+80", "127.0.0.1:-1", "127.0.0.1:80a", "127.0.0.1:080080",
		"127.0.0.1@evil.example:8080", "evil.example@127.0.0.1", "127.0.0.1/evil",
		"evil.example", "evil.example:8080", "10.0.0.1:8080", "100.64.1.2:8080", "host.ts.net:8080",
		"[127.0.0.1]", "[::1", "[]", "[]:80", "[::1]x", "[::1]:", "[::1]:0", "[::1%25lo0]:80",
		"127.0.0.1]", "[::1]:80:80", "l\u00f6calhost", "127.0.0.1?x", "127.0.0.1#x", "127.0.0.1\\x",
	}
	for _, h := range reject {
		assert.False(t, middleware.IsLoopbackRequestHost(h), "should reject %q", h)
	}
}

func TestLoopbackHost(t *testing.T) {
	called := 0
	h := middleware.LoopbackHost()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}))

	t.Run("rejects DNS-rebound Host with 403 JSON before the handler runs", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		req.Host = "evil.example:8080"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeForbidden, apiErr.Code)
		assert.Equal(t, "host header not allowed", apiErr.Message)
		assert.Zero(t, called)
	})

	t.Run("admits loopback Host", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		req.Host = "localhost:8080"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, 1, called)
	})
}

func TestAuthLoopback(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	cfg := middleware.AuthLoopbackConfig{
		LoopbackBind:   true,
		AllowedOrigins: []string{"http://localhost:5173"},
		SameOrigin:     func() string { return "http://127.0.0.1:8080" },
	}
	h := middleware.AuthLoopback(cfg)(okHandler)

	newReq := func(method, remoteAddr, host string) *http.Request {
		req := httptest.NewRequest(method, "/api/auth/status", nil)
		req.RemoteAddr = remoteAddr
		req.Host = host
		return req
	}

	for _, tc := range []struct {
		name     string
		handler  http.Handler
		method   string
		remote   string
		host     string
		origins  []string
		referers []string
		want     int
	}{
		{"allows IPv4 loopback", h, http.MethodGet, "127.0.0.1:54321", "127.0.0.1:8080", nil, nil, http.StatusOK},
		{"allows IPv6 loopback", h, http.MethodGet, "[::1]:54321", "[::1]:8080", nil, nil, http.StatusOK},
		{"allows IPv4-mapped IPv6 loopback", h, http.MethodGet, "[::ffff:127.0.0.1]:54321", "127.0.0.1:8080", nil, nil, http.StatusOK},
		{"rejects non-loopback bind", middleware.AuthLoopback(middleware.AuthLoopbackConfig{LoopbackBind: false})(okHandler), http.MethodGet, "127.0.0.1:54321", "127.0.0.1:8080", nil, nil, http.StatusForbidden},
		{"rejects httptest default 192.0.2.1 RemoteAddr", h, http.MethodGet, "192.0.2.1:1234", "127.0.0.1:8080", nil, nil, http.StatusForbidden},
		{"rejects private LAN RemoteAddr", h, http.MethodGet, "10.0.0.5:1234", "127.0.0.1:8080", nil, nil, http.StatusForbidden},
		{"rejects malformed RemoteAddr without port", h, http.MethodGet, "127.0.0.1", "127.0.0.1:8080", nil, nil, http.StatusForbidden},
		{"rejects rebound Host", h, http.MethodGet, "127.0.0.1:54321", "evil.example:8080", nil, nil, http.StatusForbidden},
		{"allows POST with same-origin Referer", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"http://127.0.0.1:8080/settings?tab=ai"}, http.StatusOK},
		{"allows DELETE with allowlisted Referer", h, http.MethodDelete, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"http://localhost:5173/setup"}, http.StatusOK},
		{"rejects POST with cross-origin Referer", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"https://evil.example/page"}, http.StatusForbidden},
		{"rejects POST with unbound alias Referer", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"http://localhost:8080/page"}, http.StatusForbidden},
		{"rejects POST with multiple Referers", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"http://127.0.0.1:8080/a", "http://127.0.0.1:8080/b"}, http.StatusForbidden},
		{"rejects POST with empty Referer", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{""}, http.StatusForbidden},
		{"rejects POST with userinfo Referer", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"http://user:pass@127.0.0.1:8080/"}, http.StatusForbidden},
		{"rejects POST with opaque Referer", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"javascript:alert(1)"}, http.StatusForbidden},
		{"rejects POST with malformed port Referer", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"http://127.0.0.1:99999/"}, http.StatusForbidden},
		{"skips Referer check on GET", h, http.MethodGet, "127.0.0.1:54321", "127.0.0.1:8080", nil, []string{"https://evil.example/"}, http.StatusOK},
		{"skips Referer fallback when Origin is present", h, http.MethodPost, "127.0.0.1:54321", "127.0.0.1:8080", []string{"http://localhost:5173"}, []string{"https://evil.example/"}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := newReq(tc.method, tc.remote, tc.host)
			for _, o := range tc.origins {
				req.Header.Add("Origin", o)
			}
			for _, r := range tc.referers {
				req.Header.Add("Referer", r)
			}
			rec := httptest.NewRecorder()
			tc.handler.ServeHTTP(rec, req)
			assert.Equal(t, tc.want, rec.Code)
		})
	}
}

// deadlineWriter records deadlines set through http.ResponseController.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	readDeadline, writeDeadline time.Time
	readErr, writeErr           error
}

func (d *deadlineWriter) SetReadDeadline(t time.Time) error {
	d.readDeadline = t
	return d.readErr
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error {
	d.writeDeadline = t
	return d.writeErr
}

// probeBody fails reads with a timeout and records whether the read deadline
// was still armed while Close (net/http's drain) ran.
type probeBody struct {
	w                *deadlineWriter
	armedDuringClose bool
}

func (p *probeBody) Read([]byte) (int, error) { return 0, errors.New("i/o timeout") }

func (p *probeBody) Close() error {
	p.armedDuringClose = !p.w.readDeadline.IsZero()
	return nil
}

func TestDeadlines(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	t.Run("bodyless requests get a write deadline but no read deadline", func(t *testing.T) {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		middleware.Deadlines(15*time.Second, 60*time.Second)(ok).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))

		assert.Equal(t, http.StatusOK, w.Code)
		assert.True(t, w.readDeadline.IsZero(), "a read deadline on a bodyless request would cancel r.Context() via net/http's background read")
		assert.WithinDuration(t, before.Add(60*time.Second), w.writeDeadline, time.Second)
	})

	t.Run("request bodies get a read deadline that is cleared at EOF", func(t *testing.T) {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		var armedDuringRead time.Time
		h := middleware.Deadlines(15*time.Second, 0)(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			armedDuringRead = w.readDeadline
			_, err := io.ReadAll(r.Body)
			if !assert.NoError(t, err) {
				return
			}
			assert.NoError(t, r.Body.Close())
		}))
		before := time.Now()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`)))
		assert.WithinDuration(t, before.Add(15*time.Second), armedDuringRead, time.Second)
		assert.True(t, w.readDeadline.IsZero(), "read deadline must be cleared once the body is consumed")
	})

	t.Run("deadline stays armed through the underlying Close drain and on read errors", func(t *testing.T) {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		body := &probeBody{w: w}
		h := middleware.Deadlines(15*time.Second, 0)(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			_, err := r.Body.Read(make([]byte, 8))
			if !assert.Error(t, err) {
				return
			}
			assert.False(t, w.readDeadline.IsZero(), "non-EOF read error must not clear the deadline")
			assert.NoError(t, r.Body.Close())
		}))
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Body = body
		h.ServeHTTP(w, req)
		assert.True(t, body.armedDuringClose, "deadline must bound net/http's drain inside Close")
		assert.True(t, w.readDeadline.IsZero(), "deadline cleared after Close returns")
	})

	t.Run("Close without reading clears the read deadline", func(t *testing.T) {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		h := middleware.Deadlines(15*time.Second, 0)(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			assert.NoError(t, r.Body.Close())
		}))
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x")))
		assert.True(t, w.readDeadline.IsZero())
	})

	t.Run("zero durations leave deadlines untouched", func(t *testing.T) {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		middleware.Deadlines(0, 0)(ok).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		assert.True(t, w.readDeadline.IsZero())
		assert.True(t, w.writeDeadline.IsZero())
	})

	t.Run("tolerates writers without deadline support", func(t *testing.T) {
		rec := httptest.NewRecorder()
		middleware.Deadlines(time.Second, time.Second)(ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	for _, tc := range []struct {
		name string
		w    *deadlineWriter
	}{
		{"read deadline failure", &deadlineWriter{ResponseRecorder: httptest.NewRecorder(), readErr: errors.New("conn closed")}},
		{"write deadline failure", &deadlineWriter{ResponseRecorder: httptest.NewRecorder(), writeErr: errors.New("conn closed")}},
	} {
		t.Run(tc.name+" returns 500 without running the handler", func(t *testing.T) {
			called := false
			h := middleware.Deadlines(time.Second, time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
			h.ServeHTTP(tc.w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x")))
			assert.Equal(t, http.StatusInternalServerError, tc.w.Code)
			assert.False(t, called)
		})
	}
}

func TestBearerAuth(t *testing.T) {
	const token = "s3cr3t-token-0123456789"
	called := 0
	h := middleware.BearerAuth(token)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}))

	serve := func(headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/orders?token="+token, nil)
		for _, v := range headers {
			req.Header.Add("Authorization", v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("accepts valid bearer token with case-insensitive scheme", func(t *testing.T) {
		for _, v := range []string{"Bearer " + token, "bearer " + token, "BEARER " + token} {
			before := called
			rec := serve(v)
			assert.Equal(t, http.StatusOK, rec.Code, v)
			assert.Equal(t, before+1, called)
		}
	})

	rejects := map[string][]string{
		"missing header (query-string token ignored)": nil,
		"wrong token":             {"Bearer wrong-token-0123456789"},
		"token prefix":            {"Bearer " + token[:len(token)-1]},
		"token with suffix":       {"Bearer " + token + "x"},
		"basic scheme":            {"Basic " + token},
		"no scheme":               {token},
		"empty token":             {"Bearer "},
		"double space":            {"Bearer  " + token},
		"trailing space":          {"Bearer " + token + " "},
		"tab separator":           {"Bearer\t" + token},
		"multiple headers":        {"Bearer " + token, "Bearer " + token},
		"empty header":            {""},
		"scheme only":             {"Bearer"},
		"embedded tab in token":   {"Bearer " + token + "\tx"},
		"embedded space in token": {"Bearer " + token + " x"},
	}
	for name, headers := range rejects {
		t.Run("rejects "+name, func(t *testing.T) {
			before := called
			rec := serve(headers...)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Equal(t, `Bearer realm="itemize"`, rec.Header().Get("WWW-Authenticate"))
			assert.Equal(t, before, called)
			assert.NotContains(t, rec.Body.String(), token)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeUnauthorized, apiErr.Code)
			assert.Equal(t, "authentication required", apiErr.Message)
		})
	}
}

func TestNormalizeAllowedOrigins(t *testing.T) {
	t.Run("nil stays nil and explicit empty stays non-nil empty", func(t *testing.T) {
		got, err := middleware.NormalizeAllowedOrigins(nil)
		require.NoError(t, err)
		assert.Nil(t, got)

		got, err = middleware.NormalizeAllowedOrigins([]string{})
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("accepts and canonicalizes http, https, and custom app schemes", func(t *testing.T) {
		got, err := middleware.NormalizeAllowedOrigins([]string{
			"tauri://localhost",
			"wails://wails.localhost",
			"capacitor://localhost",
			"https://ui.tailnet.ts.net",
			"HTTPS://UI.Tailnet.TS.net:443",
			"http://LocalHost:80",
			"http://localhost:00080",
			"https://example.com:00443",
			"http://localhost:03000",
			"http://localhost:5173",
			"https://example.com:8443",
			"http://[::1]:80",
			"http://[0:0:0:0:0:0:0:1]:00080",
			"http://[0:0:0:0:0:0:0:1]:3000",
			"http://[::1]:3000",
			"http://[::ffff:127.0.0.1]:3000",
			"http://[::ffff:7f00:1]:3000",
			"  ",
			" http://127.0.0.1:3000 ",
		})
		require.NoError(t, err)
		assert.Equal(t, []string{
			"tauri://localhost",
			"wails://wails.localhost",
			"capacitor://localhost",
			"https://ui.tailnet.ts.net",
			"http://localhost",
			"https://example.com",
			"http://localhost:3000",
			"http://localhost:5173",
			"https://example.com:8443",
			"http://[::1]",
			"http://[::1]:3000",
			"http://[::ffff:7f00:1]:3000",
			"http://127.0.0.1:3000",
		}, got)
	})

	t.Run("IPv4-mapped IPv6 allowlist entry does not grant access to IPv4 origin", func(t *testing.T) {
		origins, err := middleware.NormalizeAllowedOrigins([]string{"http://[::ffff:7f00:1]:3000"})
		require.NoError(t, err)
		assert.Equal(t, []string{"http://[::ffff:7f00:1]:3000"}, origins)

		h := middleware.CORS(middleware.CORSConfig{
			AllowedOrigins: origins,
			AllowedMethods: []string{"GET", "POST"},
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))

		// Matching IPv6 origin is allowed.
		okReq := httptest.NewRequest(http.MethodPost, "/api/sync", nil)
		okReq.Header.Set("Origin", "http://[::ffff:7f00:1]:3000")
		okRec := httptest.NewRecorder()
		h.ServeHTTP(okRec, okReq)
		assert.Equal(t, http.StatusOK, okRec.Code)
		assert.Equal(t, "http://[::ffff:7f00:1]:3000", okRec.Header().Get("Access-Control-Allow-Origin"))

		// IPv4 origin must NOT match the IPv6 allowlist entry.
		badReq := httptest.NewRequest(http.MethodPost, "/api/sync", nil)
		badReq.Header.Set("Origin", "http://127.0.0.1:3000")
		badRec := httptest.NewRecorder()
		h.ServeHTTP(badRec, badReq)
		assert.Equal(t, http.StatusForbidden, badRec.Code)
		assert.Empty(t, badRec.Header().Get("Access-Control-Allow-Origin"))
	})

	for _, bad := range []string{
		"*", "https://*.example.com", "null", "NULL", "https://example.com/path", "https://example.com/",
		"https://user:pass@example.com", "https://example.com?x=1", "https://example.com#frag",
		"localhost:3000", "example.com", "https://", "://example.com", "1http://example.com",
		"https://example.com:", "https://example.com:0", "https://example.com:70000", "https://exa mple.com",
		"https://example.com:abc", "https://exa%41mple.com", `https://example.com\`, "mailto:me@example.com",
		"http://[127.0.0.1]:3000", "http://[not-ipv6]:3000",
	} {
		t.Run("rejects "+bad, func(t *testing.T) {
			_, err := middleware.NormalizeAllowedOrigins([]string{"http://localhost:3000", bad})
			require.Error(t, err)
			assert.ErrorIs(t, err, middleware.ErrInvalidOrigin)
		})
	}
}

func TestDefaultAllowedOrigins_ReturnsFreshCopy(t *testing.T) {
	a := middleware.DefaultAllowedOrigins()
	a[0] = "https://mutated.example"
	assert.Equal(t, []string{"http://localhost:3000", "http://localhost:5173"}, middleware.DefaultAllowedOrigins())
}

func TestCORS_VaryAndRouteAwarePreflight(t *testing.T) {
	cfg := middleware.CORSConfig{
		AllowedOrigins: middleware.DefaultAllowedOrigins(),
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders: []string{"Accept", "Authorization", "Content-Type"},
	}
	cfg.RouteExists = func(r *http.Request) bool { return r.URL.Path == "/api/orders" }
	nextCalls := 0
	h := middleware.CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalls++
		w.Header().Add("Vary", "Accept-Encoding")
		http.NotFound(w, r)
	}))

	t.Run("allowed origin gets ACAO and Vary: Origin while preserving existing Vary", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rec.Header().Add("Vary", "Accept")
		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		h.ServeHTTP(rec, req)
		assert.Equal(t, "http://localhost:3000", rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, []string{"Accept", "Origin", "Accept-Encoding"}, rec.Header().Values("Vary"))
	})

	t.Run("Vary: Origin is emitted even without an Origin header", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/orders", nil))
		assert.Contains(t, rec.Header().Values("Vary"), "Origin")
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("OPTIONS for an existing route returns 204 with allow headers", func(t *testing.T) {
		before := nextCalls
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "/api/orders", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, "http://localhost:3000", rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, before, nextCalls)
	})

	t.Run("OPTIONS for an unknown route falls through without CORS allow headers", func(t *testing.T) {
		before := nextCalls
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "/does-not-exist", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, before+1, nextCalls)
		for _, hdr := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers", "Access-Control-Allow-Credentials"} {
			assert.Empty(t, rec.Header().Get(hdr), hdr)
		}
	})

	t.Run("empty allowlist emits no Vary", func(t *testing.T) {
		empty := middleware.CORS(middleware.CORSConfig{AllowedOrigins: []string{}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		empty.ServeHTTP(rec, req)
		assert.Empty(t, rec.Header().Values("Vary"))
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	})
}

// TestDeadlines_RealTCPDoesNotCancelSlowHandlers guards against the
// background-read trap: over a real connection, a handler that runs past the
// read deadline (e.g. a slow Monarch query) must keep a live r.Context() for
// both bodyless GETs and POSTs whose body was fully read.
func TestDeadlines_RealTCPDoesNotCancelSlowHandlers(t *testing.T) {
	const readDeadline = 100 * time.Millisecond
	ctxErr := make(chan error, 1)
	srv := httptest.NewServer(middleware.Deadlines(readDeadline, 5*time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			ctxErr <- err
			return
		}
		time.Sleep(4 * readDeadline)
		ctxErr <- r.Context().Err()
		w.WriteHeader(http.StatusOK)
	})))
	defer srv.Close()

	for _, tc := range []struct {
		method string
		body   io.Reader
	}{
		{http.MethodGet, nil},
		{http.MethodPost, strings.NewReader(`{"provider":"walmart"}`)},
	} {
		t.Run(tc.method, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.URL, tc.body)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.NoError(t, <-ctxErr, "r.Context() was canceled by an armed read deadline")
		})
	}
}

// TestDeadlines_BoundsUnreadBodyDiscard guards the slow-body DoS: when a
// handler answers without reading the body (401/403/404), net/http discards
// the remainder after the handler returns. The armed read deadline must bound
// that discard so a trickling client is disconnected instead of pinning the
// connection forever.
func TestDeadlines_BoundsUnreadBodyDiscard(t *testing.T) {
	const readDeadline = 150 * time.Millisecond
	srv := httptest.NewServer(middleware.Deadlines(readDeadline, 0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized) // never reads the body
	})))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	_, err = io.WriteString(conn, "POST /api/orders HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 100000\r\n\r\npartial")
	require.NoError(t, err)

	// Never send the rest of the body. The server must close the connection
	// shortly after the read deadline rather than wait for the body forever.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	start := time.Now()
	_, err = io.Copy(io.Discard, conn)
	require.NoError(t, err, "server kept the connection open past the read deadline")
	assert.Less(t, time.Since(start), 2*time.Second)
}
