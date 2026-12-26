package ci_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflow struct {
	Permissions map[string]string `yaml:"permissions"`
	Jobs        map[string]job    `yaml:"jobs"`
}

type job struct {
	Uses        string            `yaml:"uses"`
	Permissions map[string]string `yaml:"permissions"`
	Steps       []step            `yaml:"steps"`
}

type step struct {
	Name  string            `yaml:"name"`
	If    string            `yaml:"if"`
	Uses  string            `yaml:"uses"`
	Shell string            `yaml:"shell"`
	Run   string            `yaml:"run"`
	With  map[string]string `yaml:"with"`
	Env   map[string]string `yaml:"env"`
}

type goreleaserConfig struct {
	SBOMs []struct {
		Artifacts string `yaml:"artifacts"`
	} `yaml:"sboms"`
	Signs []struct {
		Cmd       string   `yaml:"cmd"`
		Signature string   `yaml:"signature"`
		Output    bool     `yaml:"output"`
		Artifacts string   `yaml:"artifacts"`
		Args      []string `yaml:"args"`
	} `yaml:"signs"`
	Notarize struct {
		MacOS []struct {
			IDs     []string `yaml:"ids"`
			Enabled string   `yaml:"enabled"`
			Sign    struct {
				Certificate string `yaml:"certificate"`
				Password    string `yaml:"password"`
			} `yaml:"sign"`
			Notarize struct {
				IssuerID string `yaml:"issuer_id"`
				KeyID    string `yaml:"key_id"`
				Key      string `yaml:"key"`
				Wait     bool   `yaml:"wait"`
				Timeout  string `yaml:"timeout"`
			} `yaml:"notarize"`
		} `yaml:"macos"`
	} `yaml:"notarize"`
	HomebrewCasks []struct {
		Name       string `yaml:"name"`
		Repository struct {
			Owner string `yaml:"owner"`
			Name  string `yaml:"name"`
			Token string `yaml:"token"`
		} `yaml:"repository"`
		Hooks map[string]any `yaml:"hooks"`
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

func TestMacOSNotarizationConfiguredInGoReleaserAndReleaseWorkflow(t *testing.T) {
	root := repoRoot(t)

	goreleaserBytes, err := os.ReadFile(filepath.Join(root, ".goreleaser.yaml"))
	if err != nil {
		t.Fatalf("read .goreleaser.yaml: %v", err)
	}
	if strings.Contains(string(goreleaserBytes), "com.apple.quarantine") {
		t.Fatal(".goreleaser.yaml should not contain com.apple.quarantine xattr workaround once binaries are signed and notarized")
	}

	var gr goreleaserConfig
	if err := yaml.Unmarshal(goreleaserBytes, &gr); err != nil {
		t.Fatalf("parse .goreleaser.yaml: %v", err)
	}
	if len(gr.Notarize.MacOS) == 0 {
		t.Fatal(".goreleaser.yaml is missing notarize.macos configuration")
	}

	mac := gr.Notarize.MacOS[0]
	if !slices.Contains(mac.IDs, "itemize") {
		t.Fatalf("notarize.macos[0].ids = %v, want itemize", mac.IDs)
	}
	wantEnabled := `{{ isEnvSet "APPLE_SIGNING_CERT_P12" }}`
	if mac.Enabled != wantEnabled {
		t.Fatalf("notarize.macos[0].enabled = %q, want %q", mac.Enabled, wantEnabled)
	}
	if mac.Sign.Certificate != "{{ .Env.APPLE_SIGNING_CERT_P12 }}" {
		t.Fatalf("notarize.macos[0].sign.certificate = %q, want {{ .Env.APPLE_SIGNING_CERT_P12 }}", mac.Sign.Certificate)
	}
	if mac.Sign.Password != "{{ .Env.APPLE_SIGNING_CERT_PASSWORD }}" {
		t.Fatalf("notarize.macos[0].sign.password = %q, want {{ .Env.APPLE_SIGNING_CERT_PASSWORD }}", mac.Sign.Password)
	}
	if mac.Notarize.IssuerID != "{{ .Env.APPLE_NOTARY_ISSUER_ID }}" {
		t.Fatalf("notarize.macos[0].notarize.issuer_id = %q, want {{ .Env.APPLE_NOTARY_ISSUER_ID }}", mac.Notarize.IssuerID)
	}
	if mac.Notarize.KeyID != "{{ .Env.APPLE_NOTARY_KEY_ID }}" {
		t.Fatalf("notarize.macos[0].notarize.key_id = %q, want {{ .Env.APPLE_NOTARY_KEY_ID }}", mac.Notarize.KeyID)
	}
	if mac.Notarize.Key != "{{ .Env.APPLE_NOTARY_KEY }}" {
		t.Fatalf("notarize.macos[0].notarize.key = %q, want {{ .Env.APPLE_NOTARY_KEY }}", mac.Notarize.Key)
	}
	if !mac.Notarize.Wait {
		t.Fatal("notarize.macos[0].notarize.wait should be true")
	}

	if len(gr.HomebrewCasks) == 0 {
		t.Fatal(".goreleaser.yaml is missing homebrew_casks configuration")
	}
	if len(gr.HomebrewCasks[0].Hooks) != 0 {
		t.Fatalf("homebrew_casks[0].hooks = %v, want empty (no quarantine xattr hook)", gr.HomebrewCasks[0].Hooks)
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
	var grStep, verifyStep *step
	grIdx, verifyIdx := -1, -1
	for i := range grJob.Steps {
		if strings.Contains(grJob.Steps[i].Uses, "goreleaser/goreleaser-action") {
			grStep = &grJob.Steps[i]
			grIdx = i
		}
		if grJob.Steps[i].Name == "Verify Apple signing secrets" {
			verifyStep = &grJob.Steps[i]
			verifyIdx = i
		}
	}
	if verifyStep == nil {
		t.Fatal("goreleaser job is missing 'Verify Apple signing secrets' step")
	}
	if grStep == nil {
		t.Fatal("goreleaser job is missing goreleaser-action step")
	}
	if verifyIdx >= grIdx {
		t.Fatalf("Verify Apple signing secrets (%d) must run before goreleaser (%d)", verifyIdx, grIdx)
	}
	if !strings.Contains(verifyStep.If, "github.repository == 'eshaffer321/itemize'") {
		t.Fatalf("Verify Apple signing secrets if = %q, want github.repository == 'eshaffer321/itemize'", verifyStep.If)
	}
	for _, secretName := range []string{
		"APPLE_SIGNING_CERT_P12",
		"APPLE_SIGNING_CERT_PASSWORD",
		"APPLE_NOTARY_KEY",
		"APPLE_NOTARY_KEY_ID",
		"APPLE_NOTARY_ISSUER_ID",
	} {
		wantEnv := "secrets." + secretName
		if !strings.Contains(verifyStep.Env[secretName], wantEnv) {
			t.Fatalf("verifyStep env %s = %q, want %s", secretName, verifyStep.Env[secretName], wantEnv)
		}
		if !strings.Contains(verifyStep.Run, secretName) {
			t.Fatalf("verifyStep run script does not check %s", secretName)
		}
		if !strings.Contains(grStep.Env[secretName], wantEnv) {
			t.Fatalf("goreleaser step env %s = %q, want %s", secretName, grStep.Env[secretName], wantEnv)
		}
	}
}

func TestReleaseSupplyChainConfigured(t *testing.T) {
	root := repoRoot(t)

	goreleaserBytes, err := os.ReadFile(filepath.Join(root, ".goreleaser.yaml"))
	if err != nil {
		t.Fatalf("read .goreleaser.yaml: %v", err)
	}
	var gr goreleaserConfig
	if err := yaml.Unmarshal(goreleaserBytes, &gr); err != nil {
		t.Fatalf("parse .goreleaser.yaml: %v", err)
	}

	if len(gr.SBOMs) == 0 || gr.SBOMs[0].Artifacts != "archive" {
		t.Fatalf(".goreleaser.yaml sboms = %+v, want at least one entry with artifacts: archive", gr.SBOMs)
	}
	if len(gr.Signs) == 0 {
		t.Fatal(".goreleaser.yaml is missing signs configuration")
	}
	sign := gr.Signs[0]
	if sign.Cmd != "cosign" {
		t.Fatalf("signs[0].cmd = %q, want cosign", sign.Cmd)
	}
	if sign.Artifacts != "checksum" {
		t.Fatalf("signs[0].artifacts = %q, want checksum", sign.Artifacts)
	}
	if sign.Signature != "${artifact}.sigstore.json" {
		t.Fatalf("signs[0].signature = %q, want ${artifact}.sigstore.json", sign.Signature)
	}
	if !sign.Output {
		t.Fatal("signs[0].output should be true so checksums.txt.sigstore.json is uploaded")
	}
	for _, wantArg := range []string{"sign-blob", "--bundle=${signature}", "--yes"} {
		if !slices.Contains(sign.Args, wantArg) {
			t.Fatalf("signs[0].args = %v, missing %q", sign.Args, wantArg)
		}
	}

	releaseBytes, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read release workflow: %v", err)
	}
	var rel workflow
	if err := yaml.Unmarshal(releaseBytes, &rel); err != nil {
		t.Fatalf("parse release workflow: %v", err)
	}
	if rel.Permissions["contents"] != "read" {
		t.Fatalf("top-level permissions.contents = %q, want read", rel.Permissions["contents"])
	}

	grJob, ok := rel.Jobs["goreleaser"]
	if !ok {
		t.Fatal("release workflow is missing the goreleaser job")
	}
	for _, perm := range []string{"contents", "id-token", "attestations"} {
		if grJob.Permissions[perm] != "write" {
			t.Fatalf("goreleaser job permissions[%q] = %q, want write", perm, grJob.Permissions[perm])
		}
	}

	syftIdx, cosignIdx, goreleaserIdx, attestIdx := -1, -1, -1, -1
	for i := range grJob.Steps {
		s := grJob.Steps[i]
		switch {
		case strings.Contains(s.Uses, "anchore/sbom-action/download-syft"):
			syftIdx = i
		case strings.Contains(s.Uses, "sigstore/cosign-installer"):
			cosignIdx = i
		case strings.Contains(s.Uses, "goreleaser/goreleaser-action"):
			goreleaserIdx = i
		case strings.Contains(s.Uses, "actions/attest-build-provenance"):
			attestIdx = i
		}
	}

	if syftIdx == -1 || cosignIdx == -1 || goreleaserIdx == -1 || attestIdx == -1 {
		t.Fatalf("missing required release steps: syft=%d cosign=%d goreleaser=%d attest=%d", syftIdx, cosignIdx, goreleaserIdx, attestIdx)
	}
	if syftIdx >= goreleaserIdx || cosignIdx >= goreleaserIdx {
		t.Fatalf("syft (%d) and cosign (%d) must be installed before goreleaser (%d)", syftIdx, cosignIdx, goreleaserIdx)
	}
	if attestIdx <= goreleaserIdx {
		t.Fatalf("attest-build-provenance (%d) must run after goreleaser (%d)", attestIdx, goreleaserIdx)
	}

	grVersion := grJob.Steps[goreleaserIdx].With["version"]
	semverRe := regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	if !semverRe.MatchString(grVersion) {
		t.Fatalf("goreleaser-action version = %q, want explicit semver (e.g. v2.20.3)", grVersion)
	}

	subjectPath := grJob.Steps[attestIdx].With["subject-path"]
	if !strings.Contains(subjectPath, "dist/*.tar.gz") || !strings.Contains(subjectPath, "dist/checksums.txt") {
		t.Fatalf("attest-build-provenance subject-path = %q, want dist/*.tar.gz and dist/checksums.txt", subjectPath)
	}
}

func TestWorkflowActionsPinnedToCommitSHAs(t *testing.T) {
	root := repoRoot(t)
	shaRe := regexp.MustCompile(`@[0-9a-f]{40}$`)
	workflowDir := filepath.Join(root, ".github", "workflows")

	var paths []string
	for _, pattern := range []string{"*.yml", "*.yaml"} {
		matches, err := filepath.Glob(filepath.Join(workflowDir, pattern))
		if err != nil {
			t.Fatalf("glob %s: %v", pattern, err)
		}
		paths = append(paths, matches...)
	}
	if len(paths) == 0 {
		t.Fatalf("no workflow files found in %s", workflowDir)
	}

	for _, path := range paths {
		name := filepath.Base(path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var wf workflow
		if err := yaml.Unmarshal(data, &wf); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for jobName, j := range wf.Jobs {
			if j.Uses != "" && !strings.HasPrefix(j.Uses, "./") && !shaRe.MatchString(j.Uses) {
				t.Errorf("%s job %q uses unpinned reusable workflow %q; pin to a 40-char commit SHA", name, jobName, j.Uses)
			}
			for i, s := range j.Steps {
				if s.Uses == "" || strings.HasPrefix(s.Uses, "./") {
					continue
				}
				if !shaRe.MatchString(s.Uses) {
					t.Errorf("%s job %q step[%d] (%q) uses unpinned action %q; pin to a 40-char commit SHA", name, jobName, i, s.Name, s.Uses)
				}
			}
		}
	}
}

func TestSecurityDocsAndReleaseVerificationPresent(t *testing.T) {
	root := repoRoot(t)

	secBytes, err := os.ReadFile(filepath.Join(root, "SECURITY.md"))
	if err != nil {
		t.Fatalf("read SECURITY.md: %v", err)
	}
	if !strings.Contains(string(secBytes), "security/advisories/new") {
		t.Fatal("SECURITY.md should reference GitHub Private Vulnerability Reporting (security/advisories/new)")
	}

	readmeBytes, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	readme := string(readmeBytes)
	for _, want := range []string{
		"### Verifying releases",
		"gh attestation verify",
		"cosign verify-blob",
		"shasum -a 256",
	} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.md is missing %q in release verification docs", want)
		}
	}
}

func TestPreCommitChecksStagedWebTypes(t *testing.T) {
	root := repoRoot(t)

	makefileBytes, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	makefile := string(makefileBytes)
	if !strings.Contains(makefile, "pre-commit-local: check-fmt-staged check-web-types-staged lint vet") {
		t.Fatal("Makefile pre-commit-local must include check-web-types-staged")
	}
	if !strings.Contains(makefile, "$(GOCMD) run ./scripts/checkwebtypes $(TYGO)") {
		t.Fatal("Makefile check-web-types-staged target must invoke $(GOCMD) run ./scripts/checkwebtypes $(TYGO)")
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
