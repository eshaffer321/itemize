// Package webui serves the embedded single-page frontend (see package web).
//
// It is a plain http.Handler over an fs.FS so it can be tested without a built
// frontend and mounted by internal/api as the router's fallback.
package webui

import (
	"bytes"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

const (
	indexName = "index.html"

	// The app is same-origin only: it loads nothing from elsewhere and cannot
	// be framed, so financial data never leaves 127.0.0.1 via the page itself.
	contentSecurityPolicy = "default-src 'self'; frame-ancestors 'none'"

	unbuiltPage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>itemize</title></head>
<body style="font-family:system-ui,sans-serif;max-width:40rem;margin:3rem auto;padding:0 1rem">
<h1>The itemize web UI is not built into this binary</h1>
<p>The API still works at <code>/api</code>. To include the UI, build from a clone with
Node 22.12+ installed: <code>make build</code>, or use a release binary.</p>
</body></html>
`
)

// Handler serves assets, falling back to index.html for extensionless paths so
// client-side routes survive a reload. notFound answers everything that must
// not fall back to the app: non-GET/HEAD requests, /api paths, dotfiles and
// missing files that look like assets.
func Handler(assets fs.FS, notFound http.Handler) http.Handler {
	return &handler{assets: assets, notFound: notFound}
}

type handler struct {
	assets   fs.FS
	notFound http.Handler
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.notFound.ServeHTTP(w, r)
		return
	}

	clean := path.Clean("/" + r.URL.Path)
	if clean == "/api" || strings.HasPrefix(clean, "/api/") || hasDotSegment(clean) {
		h.notFound.ServeHTTP(w, r)
		return
	}

	name := strings.TrimPrefix(clean, "/")
	if name == "" {
		name = indexName
	}
	if h.serve(w, r, name) {
		return
	}
	if name != indexName && path.Ext(name) != "" { // a missing asset, not a client route
		h.notFound.ServeHTTP(w, r)
		return
	}
	if h.serve(w, r, indexName) {
		return
	}
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(unbuiltPage))
	}
}

// serve writes the named regular file and reports whether it existed. Content
// is read and served directly rather than via http.ServeFileFS, which redirects
// any */index.html request.
func (h *handler) serve(w http.ResponseWriter, r *http.Request, name string) bool {
	info, err := fs.Stat(h.assets, name)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := fs.ReadFile(h.assets, name)
	if err != nil {
		return false
	}
	setSecurityHeaders(w)
	if name == indexName {
		w.Header().Set("Cache-Control", "no-cache")
	} else if strings.HasPrefix(name, "assets/") {
		// Vite content-hashes everything under assets/.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	return true
}

func setSecurityHeaders(w http.ResponseWriter) {
	hd := w.Header()
	hd.Set("Content-Security-Policy", contentSecurityPolicy)
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Referrer-Policy", "no-referrer")
}

func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}
