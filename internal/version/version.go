// Package version holds build-time metadata that is injected via -ldflags
// during a GoReleaser (or manual) build, with a runtime/debug.ReadBuildInfo
// fallback for tagged `go install ...@latest` / `@vX.Y.Z` builds. Local
// checkouts (`go build`, `make build`, `go run`, `go test`) stay at "dev"
// even when checked out on a git tag.
package version

import (
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"
)

// These are overridden at build time via:
//
//	-X github.com/eshaffer321/itemize/internal/version.Version={{.Version}}
//	-X github.com/eshaffer321/itemize/internal/version.Commit={{.Commit}}
//	-X github.com/eshaffer321/itemize/internal/version.Date={{.Date}}
var (
	Version = "dev"
	Commit  = "unknown"
	Date    = "unknown"
)

var (
	taggedSemverRe        = regexp.MustCompile(`^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)
	pseudoVersionSuffixRe = regexp.MustCompile(`(?:^|\.)\d{14}-[0-9a-f]{12}$`)
)

// Init populates Version, Commit, and Date from embedded build info when
// they were not already overridden at link time. Call once at startup from main.
func Init() {
	initFromBuildInfo(debug.ReadBuildInfo)
}

func initFromBuildInfo(read func() (*debug.BuildInfo, bool)) {
	if bi, ok := read(); ok {
		Version, Commit, Date = resolveBuildInfo(Version, Commit, Date, bi)
	}
}

func isTaggedModuleVersion(v string) bool {
	if !taggedSemverRe.MatchString(v) {
		return false
	}
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		if pseudoVersionSuffixRe.MatchString(v[idx+1:]) {
			return false
		}
	}
	return true
}

func resolveBuildInfo(ver, commit, date string, bi *debug.BuildInfo) (string, string, string) {
	ver = strings.TrimSpace(ver)
	if ver == "" {
		ver = "dev"
	}
	commit = strings.TrimSpace(commit)
	if commit == "" {
		commit = "unknown"
	}
	date = strings.TrimSpace(date)
	if date == "" {
		date = "unknown"
	}
	if bi == nil {
		return ver, commit, date
	}

	var (
		hasVCS      bool
		vcsRev      string
		vcsTime     string
		vcsModified bool
	)
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs":
			if strings.TrimSpace(s.Value) != "" {
				hasVCS = true
			}
		case "vcs.revision":
			vcsRev = strings.TrimSpace(s.Value)
			if vcsRev != "" {
				hasVCS = true
			}
		case "vcs.time":
			vcsTime = strings.TrimSpace(s.Value)
		case "vcs.modified":
			vcsModified = strings.TrimSpace(s.Value) == "true"
		}
	}

	mv := strings.TrimSpace(bi.Main.Version)
	if ver == "dev" && !hasVCS && bi.Main.Replace == nil && strings.TrimSpace(bi.Main.Sum) != "" && isTaggedModuleVersion(mv) {
		ver = strings.TrimPrefix(mv, "v")
	}
	if commit == "unknown" && vcsRev != "" {
		if vcsModified {
			commit = vcsRev + "-dirty"
		} else {
			commit = vcsRev
		}
	}
	if date == "unknown" && vcsTime != "" {
		date = vcsTime
	}

	return ver, commit, date
}

// String returns a human-readable version string suitable for printing from
// the `-version`/`version` CLI entry point. It intentionally distinguishes
// dev builds from tagged releases so a stale local binary is obvious at a
// glance instead of requiring a git log / file-timestamp investigation.
func String() string {
	v := strings.TrimSpace(Version)
	if v == "" || v == "dev" {
		return fmt.Sprintf("itemize dev-build (commit %s, built %s)", Commit, Date)
	}
	if Commit == "unknown" && Date == "unknown" {
		return fmt.Sprintf("itemize %s", v)
	}
	return fmt.Sprintf("itemize %s (commit %s, built %s)", v, Commit, Date)
}
