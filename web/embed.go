// Package web embeds the compiled frontend (web/dist, built by `make web`).
//
// dist/ is not committed except for a .gitkeep placeholder, so a plain
// `go build` or `go install` yields a binary whose UI shows a "not built" page.
// Release builds run the web build first (see .goreleaser.yaml).
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var distFS embed.FS

// Dist returns the built frontend rooted at dist/ (index.html at the top).
func Dist() fs.FS {
	// fs.Sub only fails on an invalid path; "dist" is a constant valid one.
	sub, _ := fs.Sub(distFS, "dist")
	return sub
}
