package api_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

func newUIServer(t *testing.T, cfg api.Config) *api.Server {
	t.Helper()
	assets := fstest.MapFS{"index.html": {Data: []byte("<html>app</html>")}}
	return api.NewServer(cfg, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler), api.WithUIAssets(assets))
}

func uiRequest(method, target string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.Host = "127.0.0.1:8080"
	return req
}

func TestServer_ServesUIOutsideAPI(t *testing.T) {
	cfg := api.DefaultConfig()
	cfg.Port = 8080
	srv := newUIServer(t, cfg)

	for _, p := range []string{"/", "/runs/42"} {
		rec := serveRouter(srv, uiRequest(http.MethodGet, p))
		require.Equal(t, http.StatusOK, rec.Code, p)
		assert.Equal(t, "<html>app</html>", rec.Body.String(), p)
	}
}

func TestServer_UnknownAPIRouteStaysJSON404(t *testing.T) {
	cfg := api.DefaultConfig()
	cfg.Port = 8080
	srv := newUIServer(t, cfg)

	rec := serveRouter(srv, uiRequest(http.MethodGet, "/api/nope"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	var apiErr dto.APIError
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeNotFound, apiErr.Code)
}

func TestServer_UIDoesNotShadowAPIOrHealth(t *testing.T) {
	cfg := api.DefaultConfig()
	cfg.Port = 8080
	srv := newUIServer(t, cfg)

	rec := serveRouter(srv, uiRequest(http.MethodGet, "/health"))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "<html>")
}

func TestServer_UIRejectsRebindingHost(t *testing.T) {
	cfg := api.DefaultConfig()
	cfg.Port = 8080
	srv := newUIServer(t, cfg)

	req := uiRequest(http.MethodGet, "/")
	req.Host = "evil.example"
	assert.Equal(t, http.StatusForbidden, serveRouter(srv, req).Code)
}

func TestServer_UIIsPublicButAPIStillNeedsToken(t *testing.T) {
	cfg := api.DefaultConfig()
	cfg.Port = 8080
	cfg.BearerToken = testAPIToken
	srv := newUIServer(t, cfg)

	assert.Equal(t, http.StatusOK, serveRouter(srv, uiRequest(http.MethodGet, "/")).Code)
	assert.Equal(t, http.StatusUnauthorized, serveRouter(srv, uiRequest(http.MethodGet, "/api/status")).Code)
}

func TestServer_UIPathIsNotARouteForCORSPreflight(t *testing.T) {
	cfg := api.DefaultConfig()
	cfg.Port = 8080
	srv := newUIServer(t, cfg)

	// An allowlisted origin, so only route matching can decide the outcome: a
	// real route would be admitted (204 with allow headers); the UI fallback
	// must not count as one.
	pre := uiRequest(http.MethodOptions, "/ui-only-path")
	pre.Header.Set("Origin", "http://localhost:3000")
	pre.Header.Set("Access-Control-Request-Method", "GET")
	rec := serveRouter(srv, pre)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	for _, h := range corsAllowHeaders {
		assert.Empty(t, rec.Header().Get(h), h)
	}

	// Control: the same preflight against a real API route is admitted.
	ctl := uiRequest(http.MethodOptions, "/api/status")
	ctl.Header.Set("Origin", "http://localhost:3000")
	ctl.Header.Set("Access-Control-Request-Method", "GET")
	ctlRec := serveRouter(srv, ctl)
	assert.Equal(t, http.StatusNoContent, ctlRec.Code)
	assert.Equal(t, "http://localhost:3000", ctlRec.Header().Get("Access-Control-Allow-Origin"))
}
