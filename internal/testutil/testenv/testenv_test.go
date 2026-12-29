package testenv

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"gopkg.in/yaml.v3"
)

func TestIsolate_ReplacesEveryLiveStateVar(t *testing.T) {
	synthetic := t.TempDir() // stands in for the developer's real home and data
	exported := map[string]string{
		envHome:            synthetic,
		envUserProfile:     synthetic,
		envDBPath:          filepath.Join(synthetic, "monarch_sync.db"),
		envDisableKeychain: "0",
	}
	for _, name := range unsetVars {
		exported[name] = filepath.Join(synthetic, "live-"+strings.ToLower(name))
	}
	for name, value := range exported {
		t.Setenv(name, value)
	}

	t.Run("isolated", func(t *testing.T) {
		home := Isolate(t)

		if home == synthetic || strings.HasPrefix(home, synthetic) {
			t.Fatalf("Isolate returned home %q inside the developer's home %q", home, synthetic)
		}
		entries, err := os.ReadDir(home)
		if err != nil {
			t.Fatalf("isolated home must exist: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("isolated home must start empty, found %d entries", len(entries))
		}
		for _, name := range []string{envHome, envUserProfile} {
			if got := os.Getenv(name); got != home {
				t.Errorf("%s = %q, want isolated home %q", name, got, home)
			}
		}
		if got := os.Getenv(envDisableKeychain); got != "1" {
			t.Errorf("%s = %q, want \"1\"", envDisableKeychain, got)
		}

		db := os.Getenv(envDBPath)
		if db == "" || strings.HasPrefix(db, synthetic) {
			t.Errorf("%s = %q, want a fresh temp file outside %q", envDBPath, db, synthetic)
		}
		if info, err := os.Stat(filepath.Dir(db)); err != nil || !info.IsDir() {
			t.Errorf("%s parent dir must exist so SQLite can create the file: %v", envDBPath, err)
		}
		if _, err := os.Stat(db); !os.IsNotExist(err) {
			t.Errorf("%s must not exist before the test opens it, stat err = %v", envDBPath, err)
		}

		for _, name := range unsetVars {
			if value, ok := os.LookupEnv(name); ok {
				t.Errorf("%s survived Isolate with value %q; want it unset", name, value)
			}
		}
	})

	for name, want := range exported {
		if got := os.Getenv(name); got != want {
			t.Errorf("after the isolated test, %s = %q; want the original %q restored", name, got, want)
		}
	}
}

// TestIsolate_IgnoresConfigInStartingDir covers config read relative to the
// working directory: config.LoadOrEnv loads ./config.yaml, and its values beat
// every env var Isolate clears.
func TestIsolate_IgnoresConfigInStartingDir(t *testing.T) {
	developerDir := t.TempDir() // stands in for the checkout holding a live config.yaml
	liveDB := filepath.Join(developerDir, "live.db")
	liveConfig := "monarch:\n  cookie: session_id=live-config-cookie\nstorage:\n  database_path: " + liveDB + "\n"
	if err := os.WriteFile(filepath.Join(developerDir, "config.yaml"), []byte(liveConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(developerDir)

	t.Run("isolated", func(t *testing.T) {
		Isolate(t)

		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if sameDir(t, wd, developerDir) {
			t.Errorf("working directory is still %q; want a fresh temp dir", wd)
		}
		if entries, err := os.ReadDir(wd); err != nil || len(entries) != 0 {
			t.Errorf("isolated working directory must exist and start empty: %d entries, err %v", len(entries), err)
		}

		cfg := config.LoadOrEnv()
		if cfg.FromConfigFile || cfg.Monarch.Cookie != "" || cfg.Storage.DatabasePath == liveDB {
			t.Errorf("LoadOrEnv read the starting directory's config.yaml: FromConfigFile=%v cookie=%q db=%q",
				cfg.FromConfigFile, cfg.Monarch.Cookie, cfg.Storage.DatabasePath)
		}
	})

	if wd, err := os.Getwd(); err != nil || !sameDir(t, wd, developerDir) {
		t.Errorf("after the isolated test, working directory = %q (err %v); want %q restored", wd, err, developerDir)
	}
}

func sameDir(t *testing.T, a, b string) bool {
	t.Helper()
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		t.Fatalf("resolve %q / %q: %v / %v", a, b, errA, errB)
	}
	return ra == rb
}

func TestIsolate_GivesEachTestItsOwnHome(t *testing.T) {
	var homes []string
	for range 2 {
		t.Run("isolated", func(t *testing.T) {
			homes = append(homes, Isolate(t))
		})
	}
	if homes[0] == homes[1] {
		t.Fatalf("two tests shared isolated home %q", homes[0])
	}
}

// TestCIExportsCanaryForEveryIsolatedVar keeps the CI test step's canary env
// in step with Isolate, so a test that skips Isolate fails in CI. HOME and
// USERPROFILE stay real there: the Go toolchain and setup-go cache need them.
func TestCIExportsCanaryForEveryIsolatedVar(t *testing.T) {
	ci, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read CI workflow: %v", err)
	}
	missing, err := missingCanaries(ci, canaryVars())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range missing {
		t.Errorf(".github/workflows/ci.yml: step %q does not receive a canary value for %s", ciTestStep, name)
	}
}

func TestMissingCanaries_ReadsOnlyTheEnvThatReachesTheTestStep(t *testing.T) {
	names := []string{"MONARCH_COOKIE", "OPENAI_API_KEY"}
	cases := []struct {
		name string
		yaml string
		want []string
	}{
		{"canaries on another step", `
jobs:
  test:
    steps:
      - name: Download dependencies
        env: {MONARCH_COOKIE: canary, OPENAI_API_KEY: canary}
        run: go mod download
      - name: ` + ciTestStep + `
        run: go test ./...
`, names},
		{"canaries in another job", `
jobs:
  lint:
    env: {MONARCH_COOKIE: canary, OPENAI_API_KEY: canary}
    steps: [{name: Lint, run: make lint}]
  test:
    steps: [{name: ` + ciTestStep + `, run: go test ./...}]
`, names},
		{"workflow, job and step env all reach the step", `
env: {MONARCH_COOKIE: canary}
jobs:
  test:
    env: {OPENAI_API_KEY: ""}
    steps:
      - name: ` + ciTestStep + `
        env: {OPENAI_API_KEY: canary}
        run: go test ./...
`, nil},
		{"empty value is not a canary", `
jobs:
  test:
    steps:
      - name: ` + ciTestStep + `
        env: {MONARCH_COOKIE: canary, OPENAI_API_KEY: ""}
        run: go test ./...
`, []string{"OPENAI_API_KEY"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := missingCanaries([]byte(tc.yaml), names)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("missing = %v, want %v", got, tc.want)
			}
		})
	}

	if _, err := missingCanaries([]byte("jobs: {test: {steps: [{name: Other, run: go test ./...}]}}"), names); err == nil {
		t.Error("want an error when no step is named " + ciTestStep)
	}
}

// ciTestStep is the CI step that runs go test.
const ciTestStep = "Run tests with coverage"

// canaryVars are the vars CI must export to the test step: everything Isolate
// handles except HOME and USERPROFILE.
func canaryVars() []string {
	return append([]string{envDBPath, envDisableKeychain}, unsetVars...)
}

// missingCanaries returns the names, in order, that the single step named
// ciTestStep does not receive with a non-empty value, counting the workflow,
// job and step env that apply to it.
func missingCanaries(workflowYAML []byte, names []string) ([]string, error) {
	var wf struct {
		Env  map[string]string `yaml:"env"`
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []struct {
				Name string            `yaml:"name"`
				Run  string            `yaml:"run"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(workflowYAML, &wf); err != nil {
		return nil, fmt.Errorf("parse workflow: %w", err)
	}

	var effective map[string]string
	found := 0
	for _, job := range wf.Jobs {
		for _, step := range job.Steps {
			if step.Name != ciTestStep {
				continue
			}
			found++
			if !strings.Contains(step.Run, "go test") {
				return nil, fmt.Errorf("step %q no longer runs go test", ciTestStep)
			}
			effective = map[string]string{}
			maps.Copy(effective, wf.Env)
			maps.Copy(effective, job.Env)
			maps.Copy(effective, step.Env)
		}
	}
	if found != 1 {
		return nil, fmt.Errorf("want exactly one step named %q, found %d", ciTestStep, found)
	}

	var missing []string
	for _, name := range names {
		if strings.TrimSpace(effective[name]) == "" {
			missing = append(missing, name)
		}
	}
	return missing, nil
}

// harmlessVars are env var names in itemize's source that Isolate deliberately
// leaves alone: they neither point at live state nor select a login, key,
// backend or account, so a developer's value cannot leak real data into a test.
var harmlessVars = map[string]string{
	"LOG_LEVEL":                     "log verbosity",
	"LOG_FORMAT":                    "log format",
	"NO_COLOR":                      "terminal color",
	"MONARCH_SYNC_TAG":              "tag name applied to synced transactions",
	"MONARCH_SYNC_TAG_COLOR":        "tag color",
	"MONARCH_REVIEW_LOW_CONFIDENCE": "review flag toggle",
	"MONARCH_INCLUDE_ORDER_LINKS":   "notes formatting toggle",
	"ITEMIZE_API_ALLOWED_ORIGINS":   "CORS allow-list for itemize serve",
	"WAYLAND_DISPLAY":               "Linux Wayland display check for auto-opening a browser",
	"ITEMIZE_NO_TELEMETRY":          "opt-out only; can only disable telemetry",
	"DO_NOT_TRACK":                  "opt-out only; can only disable telemetry",
	"COSTCO_WAREHOUSE":              "warehouse number setting",
	"COSTCO_LOOKBACK_DAYS":          "sync window",
	"COSTCO_MAX_ORDERS":             "sync cap",
	"AMAZON_LOOKBACK_DAYS":          "sync window",
	"AMAZON_MAX_ORDERS":             "sync cap",
	"TARGET_LOOKBACK_DAYS":          "sync window",
	"TARGET_MAX_ORDERS":             "sync cap",
	"HOMEDEPOT_LOOKBACK_DAYS":       "sync window",
	"HOMEDEPOT_MAX_ORDERS":          "sync cap",
	"WALMART_LOOKBACK_DAYS":         "sync window",
	"WALMART_MAX_ORDERS":            "sync cap",
	"MONARCH_TOKEN":                 "never read; only stripped from the agy subprocess env",
	"GOOGLE_API_KEY":                "never read; only stripped from the agy subprocess env",
	"IN_STORE":                      "not an env var: order channel constant",
	"SENTRY_DSN_PLACEHOLDER":        "not an env var: build-time placeholder",
	"POSTHOG_API_KEY_PLACEHOLDER":   "not an env var: build-time placeholder",
}

// externalVars are handled by Isolate but never named in itemize's own source:
// os.UserHomeDir reads them.
var externalVars = []string{envHome, envUserProfile}

var envNameLiteral = regexp.MustCompile(`"([A-Z][A-Z0-9]*_[A-Z0-9_]+)"`)

// TestIsolate_ClassifiesEveryEnvVarInSource fails when non-test code under
// internal/ or cmd/ names an env var that Isolate neither handles nor lists in
// harmlessVars, so a new credential or path override cannot slip past it.
func TestIsolate_ClassifiesEveryEnvVarInSource(t *testing.T) {
	handled := map[string]bool{envHome: true, envUserProfile: true, envDBPath: true, envDisableKeychain: true}
	for _, name := range unsetVars {
		handled[name] = true
	}

	inSource := map[string][]string{}
	repoRoot := filepath.Join("..", "..", "..")
	for _, dir := range []string{"internal", "cmd"} {
		root := filepath.Join(repoRoot, dir)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path) // #nosec G304 -- walking this repository's own source tree
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(repoRoot, path)
			for _, m := range envNameLiteral.FindAllStringSubmatch(string(src), -1) {
				if !slices.Contains(inSource[m[1]], rel) {
					inSource[m[1]] = append(inSource[m[1]], rel)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan %s: %v", root, err)
		}
	}
	if len(inSource) == 0 {
		t.Fatal("found no env var names in source; is the repo root path wrong?")
	}

	for _, name := range slices.Sorted(maps.Keys(inSource)) {
		files := inSource[name]
		if !handled[name] && harmlessVars[name] == "" {
			t.Errorf("%s (in %s) is neither handled by Isolate nor listed in harmlessVars: "+
				"add it to unsetVars if it points at live state or selects a credential, backend or account; "+
				"otherwise add it to harmlessVars with the reason", name, strings.Join(files, ", "))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(harmlessVars)) {
		if _, ok := inSource[name]; !ok {
			t.Errorf("harmlessVars lists %s, which no longer appears in source; remove it", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(handled)) {
		if _, ok := inSource[name]; !ok && !slices.Contains(externalVars, name) {
			t.Errorf("Isolate handles %s, which no longer appears in source; remove it or add it to externalVars", name)
		}
	}
}
