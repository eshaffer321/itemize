package ci_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflow struct {
	Jobs map[string]job `yaml:"jobs"`
}

type job struct {
	Steps []step `yaml:"steps"`
}

type step struct {
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Env  map[string]string `yaml:"env"`
}

type goreleaserConfig struct {
	HomebrewCasks []struct {
		Name       string `yaml:"name"`
		Repository struct {
			Owner string `yaml:"owner"`
			Name  string `yaml:"name"`
			Token string `yaml:"token"`
		} `yaml:"repository"`
	} `yaml:"homebrew_casks"`
}

func TestCodecovUploadSkippedForDependabotPRs(t *testing.T) {
	root := repoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read ci workflow: %v", err)
	}

	var ci workflow
	if err := yaml.Unmarshal(data, &ci); err != nil {
		t.Fatalf("parse ci workflow: %v", err)
	}

	testJob, ok := ci.Jobs["test"]
	if !ok {
		t.Fatal("ci workflow is missing the test job")
	}

	var codecovStep *step
	for i := range testJob.Steps {
		if testJob.Steps[i].Name == "Upload coverage reports to Codecov" {
			codecovStep = &testJob.Steps[i]
			break
		}
	}
	if codecovStep == nil {
		t.Fatal("test job is missing the Codecov upload step")
	}
	if !strings.Contains(codecovStep.Uses, "codecov/codecov-action") {
		t.Fatalf("Codecov step uses %q, want codecov/codecov-action", codecovStep.Uses)
	}
	if !strings.Contains(codecovStep.If, "github.event_name != 'pull_request'") ||
		!strings.Contains(codecovStep.If, "dependabot[bot]") {
		t.Fatalf("Codecov upload should be skipped for Dependabot PRs, got if: %q", codecovStep.If)
	}
}

func TestHomebrewTapConfiguredInGoReleaserAndReleaseWorkflow(t *testing.T) {
	root := repoRoot(t)

	goreleaserBytes, err := os.ReadFile(filepath.Join(root, ".goreleaser.yaml"))
	if err != nil {
		t.Fatalf("read .goreleaser.yaml: %v", err)
	}
	var gr goreleaserConfig
	if err := yaml.Unmarshal(goreleaserBytes, &gr); err != nil {
		t.Fatalf("parse .goreleaser.yaml: %v", err)
	}
	if len(gr.HomebrewCasks) == 0 {
		t.Fatal(".goreleaser.yaml is missing homebrew_casks configuration")
	}
	cask := gr.HomebrewCasks[0]
	if cask.Name != "itemize" {
		t.Fatalf("homebrew_casks[0].name = %q, want itemize", cask.Name)
	}
	if cask.Repository.Owner != "eshaffer321" || cask.Repository.Name != "homebrew-tap" {
		t.Fatalf("homebrew_casks repository = %s/%s, want eshaffer321/homebrew-tap", cask.Repository.Owner, cask.Repository.Name)
	}
	// GoReleaser v2 requires strict "{{ .Env.VAR_NAME }}" syntax for repository tokens
	// (no `index .Env` or other template expressions).
	if cask.Repository.Token != "{{ .Env.HOMEBREW_TAP_TOKEN }}" {
		t.Fatalf("homebrew_casks repository token = %q, want %q", cask.Repository.Token, "{{ .Env.HOMEBREW_TAP_TOKEN }}")
	}

	releaseBytes, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read release workflow: %v", err)
	}
	var rel workflow
	if err := yaml.Unmarshal(releaseBytes, &rel); err != nil {
		t.Fatalf("parse release workflow: %v", err)
	}
	grJob, ok := rel.Jobs["goreleaser"]
	if !ok {
		t.Fatal("release workflow is missing the goreleaser job")
	}
	var grStep *step
	for i := range grJob.Steps {
		if strings.Contains(grJob.Steps[i].Uses, "goreleaser/goreleaser-action") {
			grStep = &grJob.Steps[i]
			break
		}
	}
	if grStep == nil {
		t.Fatal("goreleaser job is missing goreleaser-action step")
	}
	if !strings.Contains(grStep.Env["HOMEBREW_TAP_TOKEN"], "secrets.HOMEBREW_TAP_TOKEN") {
		t.Fatalf("goreleaser step env HOMEBREW_TAP_TOKEN = %q, want secrets.HOMEBREW_TAP_TOKEN", grStep.Env["HOMEBREW_TAP_TOKEN"])
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root from test working directory")
		}
		dir = parent
	}
}
