package version

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestResolveBuildInfo(t *testing.T) {
	tests := []struct {
		name       string
		ver        string
		commit     string
		date       string
		bi         *debug.BuildInfo
		wantVer    string
		wantCommit string
		wantDate   string
	}{
		{
			name:   "explicit ldflags take precedence over build info",
			ver:    "0.31.0",
			commit: "abc123",
			date:   "2026-12-10T00:00:00Z",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.30.0",
					Sum:     "h1:somehash=",
				},
				Settings: []debug.BuildSetting{
					{Key: "vcs", Value: "git"},
					{Key: "vcs.revision", Value: "deadbeef"},
					{Key: "vcs.time", Value: "2026-12-09T00:00:00Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			wantVer:    "0.31.0",
			wantCommit: "abc123",
			wantDate:   "2026-12-10T00:00:00Z",
		},
		{
			name:   "tagged go install release resolves version without v prefix",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Path:    "github.com/eshaffer321/itemize",
					Version: "v0.31.0",
					Sum:     "h1:somehash=",
				},
			},
			wantVer:    "0.31.0",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:   "tagged go install prerelease resolves version without v prefix",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Path:    "github.com/eshaffer321/itemize",
					Version: "v0.31.0-rc.1",
					Sum:     "h1:somehash=",
				},
			},
			wantVer:    "0.31.0-rc.1",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:   "go install pseudo-version v0.0.0 stays dev",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.0.0-20261210163559-2e721ce6b253",
					Sum:     "h1:somehash=",
				},
			},
			wantVer:    "dev",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:   "go install pseudo-version after tag stays dev",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.31.1-0.20261210163559-2e721ce6b253",
					Sum:     "h1:somehash=",
				},
			},
			wantVer:    "dev",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:   "go install pseudo-version after prerelease tag stays dev",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.31.0-rc.1.0.20261210163559-2e721ce6b253",
					Sum:     "h1:somehash=",
				},
			},
			wantVer:    "dev",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:   "local git checkout at tag stays dev and populates commit and date",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.31.0",
					Sum:     "",
				},
				Settings: []debug.BuildSetting{
					{Key: "vcs", Value: "git"},
					{Key: "vcs.revision", Value: "048aeb486263b7877e3b03faf426db28927361b9"},
					{Key: "vcs.time", Value: "2026-12-10T16:35:58Z"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			wantVer:    "dev",
			wantCommit: "048aeb486263b7877e3b03faf426db28927361b9",
			wantDate:   "2026-12-10T16:35:58Z",
		},
		{
			name:   "local dirty git checkout at tag stays dev and appends dirty suffix",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.31.0+dirty",
					Sum:     "",
				},
				Settings: []debug.BuildSetting{
					{Key: "vcs", Value: "git"},
					{Key: "vcs.revision", Value: "048aeb486263b7877e3b03faf426db28927361b9"},
					{Key: "vcs.time", Value: "2026-12-10T16:35:58Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			wantVer:    "dev",
			wantCommit: "048aeb486263b7877e3b03faf426db28927361b9-dirty",
			wantDate:   "2026-12-10T16:35:58Z",
		},
		{
			name:   "local git checkout after tag stays dev",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.31.1-0.20261210163559-2e721ce6b253",
					Sum:     "",
				},
				Settings: []debug.BuildSetting{
					{Key: "vcs", Value: "git"},
					{Key: "vcs.revision", Value: "2e721ce6b253eda6c5eaf0efbaf901340cf9d3e0"},
					{Key: "vcs.time", Value: "2026-12-10T16:35:59Z"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			wantVer:    "dev",
			wantCommit: "2e721ce6b253eda6c5eaf0efbaf901340cf9d3e0",
			wantDate:   "2026-12-10T16:35:59Z",
		},
		{
			name:   "local build without vcs stays dev",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "(devel)",
					Sum:     "",
				},
			},
			wantVer:    "dev",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:   "replaced module stays dev even with sum and tagged version",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.31.0",
					Sum:     "h1:somehash=",
					Replace: &debug.Module{
						Path: "../local",
					},
				},
			},
			wantVer:    "dev",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:   "synthetic build with both sum and vcs setting stays dev",
			ver:    "dev",
			commit: "unknown",
			date:   "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{
					Version: "v0.31.0",
					Sum:     "h1:somehash=",
				},
				Settings: []debug.BuildSetting{
					{Key: "vcs", Value: "git"},
				},
			},
			wantVer:    "dev",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:       "nil build info normalizes blank values to defaults",
			ver:        "  ",
			commit:     "",
			date:       " ",
			bi:         nil,
			wantVer:    "dev",
			wantCommit: "unknown",
			wantDate:   "unknown",
		},
		{
			name:       "nil build info preserves non-blank values",
			ver:        " 0.31.0 ",
			commit:     " abc123 ",
			date:       " 2026-12-10T00:00:00Z ",
			bi:         nil,
			wantVer:    "0.31.0",
			wantCommit: "abc123",
			wantDate:   "2026-12-10T00:00:00Z",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotVer, gotCommit, gotDate := resolveBuildInfo(tc.ver, tc.commit, tc.date, tc.bi)
			assert.Equal(t, tc.wantVer, gotVer)
			assert.Equal(t, tc.wantCommit, gotCommit)
			assert.Equal(t, tc.wantDate, gotDate)
		})
	}
}

func TestString(t *testing.T) {
	origVer, origCommit, origDate := Version, Commit, Date
	t.Cleanup(func() {
		Version, Commit, Date = origVer, origCommit, origDate
	})

	t.Run("dev build with unknown commit and date", func(t *testing.T) {
		Version, Commit, Date = "dev", "unknown", "unknown"
		assert.Equal(t, "itemize dev-build (commit unknown, built unknown)", String())
	})

	t.Run("dev build with VCS commit and date", func(t *testing.T) {
		Version, Commit, Date = "dev", "048aeb486263", "2026-12-10T16:35:58Z"
		assert.Equal(t, "itemize dev-build (commit 048aeb486263, built 2026-12-10T16:35:58Z)", String())
	})

	t.Run("release build with commit and date", func(t *testing.T) {
		Version, Commit, Date = "0.31.0", "abc123", "2026-12-10T00:00:00Z"
		assert.Equal(t, "itemize 0.31.0 (commit abc123, built 2026-12-10T00:00:00Z)", String())
	})

	t.Run("release build without commit and date (go install)", func(t *testing.T) {
		Version, Commit, Date = "0.31.0", "unknown", "unknown"
		assert.Equal(t, "itemize 0.31.0", String())
	})

	t.Run("empty version treated as dev-build", func(t *testing.T) {
		Version, Commit, Date = "", "unknown", "unknown"
		assert.Equal(t, "itemize dev-build (commit unknown, built unknown)", String())
	})
}

func TestInit(t *testing.T) {
	origVer, origCommit, origDate := Version, Commit, Date
	t.Cleanup(func() {
		Version, Commit, Date = origVer, origCommit, origDate
	})

	t.Run("Init keeps local test build as dev", func(t *testing.T) {
		Version, Commit, Date = "dev", "unknown", "unknown"
		Init()
		assert.Equal(t, "dev", Version)
	})

	t.Run("initFromBuildInfo applies tagged go install metadata", func(t *testing.T) {
		Version, Commit, Date = "dev", "unknown", "unknown"
		initFromBuildInfo(func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Main: debug.Module{
					Path:    "github.com/eshaffer321/itemize",
					Version: "v0.31.0",
					Sum:     "h1:somehash=",
				},
			}, true
		})
		assert.Equal(t, "0.31.0", Version)
		assert.Equal(t, "unknown", Commit)
		assert.Equal(t, "unknown", Date)
	})

	t.Run("initFromBuildInfo leaves globals untouched when unavailable", func(t *testing.T) {
		Version, Commit, Date = "dev", "unknown", "unknown"
		initFromBuildInfo(func() (*debug.BuildInfo, bool) {
			return nil, false
		})
		assert.Equal(t, "dev", Version)
		assert.Equal(t, "unknown", Commit)
		assert.Equal(t, "unknown", Date)
	})
}
