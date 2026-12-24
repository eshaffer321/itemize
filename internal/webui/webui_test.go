package webui_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/webui"
)

var errMarker = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "fallback-404", http.StatusNotFound)
})

func builtAssets() fstest.MapFS {
	return fstest.MapFS{
		"index.html":       {Data: []byte("<html>app</html>")},
		"assets/app-1.js":  {Data: []byte("console.log(1)")},
		"assets/app-1.css": {Data: []byte("body{}")},
		".gitkeep":         {Data: nil},
	}
}

func get(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestHandler_ServesIndexAtRoot(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, "/")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "<html>app</html>", rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/html")
	assert.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))
}

func TestHandler_ServesAssetsWithImmutableCaching(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, "/assets/app-1.js")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "console.log(1)", rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "javascript")
	assert.Contains(t, rec.Header().Get("Cache-Control"), "immutable")
}

func TestHandler_SPAFallbackForClientRoutes(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, "/runs/42")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "<html>app</html>", rec.Body.String())
}

func TestHandler_ExplicitIndexPathIsServedNotRedirected(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, "/index.html")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "<html>app</html>", rec.Body.String())
}

func TestHandler_MissingAssetIsNotAnSPAFallback(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, "/assets/missing.js")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "fallback-404")
}

func TestHandler_APIPathsNeverFallBackToIndex(t *testing.T) {
	for _, p := range []string{"/api", "/api/", "/api/nope", "/api/orders/x"} {
		rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, p)
		assert.Equal(t, http.StatusNotFound, rec.Code, p)
		assert.Contains(t, rec.Body.String(), "fallback-404", p)
	}
}

func TestHandler_DotfilesAreNotServed(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, "/.gitkeep")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestHandler_PathTraversalIsContained(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, "/assets/../../etc/passwd")
	// Cleaned to /etc/passwd: no extension, so it is a client route, never a file read.
	assert.Equal(t, "<html>app</html>", rec.Body.String())
}

func TestHandler_NonReadMethodsUseFallback(t *testing.T) {
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := get(webui.Handler(builtAssets(), errMarker), m, "/")
		assert.Equal(t, http.StatusNotFound, rec.Code, m)
		assert.Contains(t, rec.Body.String(), "fallback-404", m)
	}
}

func TestHandler_HeadHasNoBody(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodHead, "/")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Body.String())
}

func TestHandler_SecurityHeaders(t *testing.T) {
	rec := get(webui.Handler(builtAssets(), errMarker), http.MethodGet, "/")
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
	csp := rec.Header().Get("Content-Security-Policy")
	assert.Contains(t, csp, "default-src 'self'")
	assert.Contains(t, csp, "frame-ancestors 'none'")
}

func TestHandler_UnbuiltUIShowsHelpfulPage(t *testing.T) {
	unbuilt := fstest.MapFS{".gitkeep": {}}
	for _, p := range []string{"/", "/runs"} {
		rec := get(webui.Handler(unbuilt, errMarker), http.MethodGet, p)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, p)
		assert.Contains(t, rec.Body.String(), "make build", p)
	}
	// The API is unaffected by a missing UI.
	assert.Equal(t, http.StatusNotFound, get(webui.Handler(unbuilt, errMarker), http.MethodGet, "/api/x").Code)
}
