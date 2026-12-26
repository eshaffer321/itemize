package handlers

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
)

// FuzzDecodePathParam verifies chi URL parameter decoding avoids panics,
// never double-decodes when RawPath is empty, and matches url.PathUnescape
// when RawPath is set.
func FuzzDecodePathParam(f *testing.F) {
	f.Add("homedepot-refund%3AWN123456", true)
	f.Add("100%25real", true)
	f.Add("100%25real", false)
	f.Add("%ZZ", true)
	f.Add("%ZZ", false)
	f.Add("", true)
	f.Add("plain-id", false)
	f.Add("%", true)

	f.Fuzz(func(t *testing.T, param string, useRawPath bool) {
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", param)
		u := &url.URL{Path: "/test"}
		if useRawPath {
			u.RawPath = "/test/" + param
		}
		req := &http.Request{Method: http.MethodGet, URL: u}
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		got, ok := decodePathParam(req, "id")
		if !useRawPath {
			if !ok || got != param {
				t.Fatalf("without RawPath expected (%q, true), got (%q, %v)", param, got, ok)
			}
			return
		}
		want, err := url.PathUnescape(param)
		if err != nil {
			if ok {
				t.Fatalf("with invalid escape %q expected ok=false, got (%q, true)", param, got)
			}
			return
		}
		if !ok || got != want {
			t.Fatalf("with RawPath for %q expected (%q, true), got (%q, %v)", param, want, got, ok)
		}
	})
}
