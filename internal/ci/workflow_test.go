package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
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

	for _, name := range []string{"ci.yml", "release.yml"} {
		data, err := os.ReadFile(filepath.Join(root, ".github", "workflows", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var wf workflow
		if err := yaml.Unmarshal(data, &wf); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for jobName, j := range wf.Jobs {
			for i, s := range j.Steps {
				if s.Uses == "" {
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
	if !strings.Contains(makefile, "scripts/check-web-types-staged.sh $(TYGO)") {
		t.Fatal("Makefile check-web-types-staged target must invoke scripts/check-web-types-staged.sh $(TYGO)")
	}

	scriptBytes, err := os.ReadFile(filepath.Join(root, "scripts", "check-web-types-staged.sh"))
	if err != nil {
		t.Fatalf("read scripts/check-web-types-staged.sh: %v", err)
	}
	script := string(scriptBytes)

	// Every Go package configured in web/tygo.yaml must be watched by the staged-input pathspec.
	tygoBytes, err := os.ReadFile(filepath.Join(root, "web", "tygo.yaml"))
	if err != nil {
		t.Fatalf("read web/tygo.yaml: %v", err)
	}
	var tygoCfg struct {
		Packages []struct {
			Path         string   `yaml:"path"`
			IncludeFiles []string `yaml:"include_files"`
		} `yaml:"packages"`
	}
	if err := yaml.Unmarshal(tygoBytes, &tygoCfg); err != nil {
		t.Fatalf("parse web/tygo.yaml: %v", err)
	}
	const modulePrefix = "github.com/eshaffer321/itemize/"
	for _, pkg := range tygoCfg.Packages {
		relDir, ok := strings.CutPrefix(pkg.Path, modulePrefix)
		if !ok {
			t.Fatalf("unexpected tygo package path %q (want prefix %q)", pkg.Path, modulePrefix)
		}
		if len(pkg.IncludeFiles) == 0 {
			wantGlob := "'" + relDir + "/*.go'"
			if !strings.Contains(script, wantGlob) {
				t.Errorf("scripts/check-web-types-staged.sh does not watch %s from web/tygo.yaml", wantGlob)
			}
			continue
		}
		for _, file := range pkg.IncludeFiles {
			wantPath := "'" + relDir + "/" + file + "'"
			if !strings.Contains(script, wantPath) {
				t.Errorf("scripts/check-web-types-staged.sh does not watch %s from web/tygo.yaml", wantPath)
			}
		}
	}
}

func TestCheckWebTypesStagedScriptBehavior(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook script test requires POSIX bash")
	}

	root := repoRoot(t)
	scriptPath := filepath.Join(root, "scripts", "check-web-types-staged.sh")

	// Strip inherited GIT_* env vars (set when go test runs inside a git hook)
	// and disable global/system gitconfig (e.g. GPG signing or global hooks).
	cleanGitEnv := func() []string {
		env := make([]string, 0, len(os.Environ())+2)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "GIT_") {
				continue
			}
			env = append(env, kv)
		}
		return append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	}

	initRepo := func(t *testing.T) (repoDir, fakeTygo, markerFile string) {
		t.Helper()
		repoDir = t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			cmd.Env = cleanGitEnv()
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
		}
		runGit("init", "-q")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test User")

		mustWrite := func(rel, content string) {
			t.Helper()
			full := filepath.Join(repoDir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", full, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", full, err)
			}
		}

		const v1DTO = "package dto\ntype Item struct{ Name string }\n"
		mustWrite("internal/api/dto/items.go", v1DTO)
		mustWrite("internal/api/dto/items_test.go", "package dto\n")
		mustWrite("README.md", "hello\n")
		mustWrite("web/tygo.yaml", "packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/types.generated.ts\"\n")
		mustWrite("web/src/types.generated.ts", "// generated from:\n"+v1DTO)

		runGit("add", ".")
		runGit("commit", "-q", "-m", "init")

		markerFile = filepath.Join(t.TempDir(), "tygo-ran")
		fakeTygo = filepath.Join(t.TempDir(), "fake-tygo.sh")
		fakeScript := `#!/usr/bin/env bash
set -euo pipefail
touch "$FAKE_TYGO_MARKER"
cfg=""
while [[ $# -gt 0 ]]; do
  if [[ "$1" == "--config" ]]; then
    cfg="$2"
    shift 2
  else
    shift
  fi
done
re='output_path:[[:space:]]*"([^"]+)"'
while IFS= read -r line; do
  if [[ "$line" =~ $re ]]; then
    printf '// generated from:\n' > "${BASH_REMATCH[1]}"
    cat internal/api/dto/items.go >> "${BASH_REMATCH[1]}"
  fi
done < "$cfg"
`
		if err := os.WriteFile(fakeTygo, []byte(fakeScript), 0o755); err != nil {
			t.Fatalf("write fake tygo: %v", err)
		}
		return repoDir, fakeTygo, markerFile
	}

	runCheck := func(t *testing.T, repoDir, fakeTygo, markerFile string) (string, error) {
		t.Helper()
		cmd := exec.Command("/bin/bash", scriptPath, fakeTygo)
		cmd.Dir = repoDir
		cmd.Env = append(cleanGitEnv(), "FAKE_TYGO_MARKER="+markerFile)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	stageFile := func(t *testing.T, repoDir, rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		cmd := exec.Command("git", "add", rel)
		cmd.Dir = repoDir
		cmd.Env = cleanGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git add %s: %v\n%s", rel, err, out)
		}
	}

	const v2DTO = "package dto\ntype Item struct{ SKU string }\n"

	t.Run("skips without running tygo when only unrelated or dto test files are staged", func(t *testing.T) {
		repoDir, fakeTygo, marker := initRepo(t)
		stageFile(t, repoDir, "README.md", "updated\n")
		stageFile(t, repoDir, "internal/api/dto/items_test.go", "package dto // test\n")

		out, err := runCheck(t, repoDir, fakeTygo, marker)
		if err != nil {
			t.Fatalf("expected skip success, got err=%v\n%s", err, out)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("expected tygo not to run for unrelated/test staged files")
		}
	})

	t.Run("passes from staged snapshot even when unstaged working tree differs", func(t *testing.T) {
		repoDir, fakeTygo, marker := initRepo(t)
		stageFile(t, repoDir, "internal/api/dto/items.go", v2DTO)
		stageFile(t, repoDir, "web/src/types.generated.ts", "// generated from:\n"+v2DTO)
		// Unstaged working-tree edits must not poison the staged-index snapshot.
		if err := os.WriteFile(filepath.Join(repoDir, "internal/api/dto/items.go"), []byte("package dto\ntype Unstaged struct{}\n"), 0o644); err != nil {
			t.Fatalf("write unstaged dto: %v", err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "web/tygo.yaml"), []byte("output_path: \"../bad.ts\"\n"), 0o644); err != nil {
			t.Fatalf("write unstaged tygo.yaml: %v", err)
		}

		out, err := runCheck(t, repoDir, fakeTygo, marker)
		if err != nil {
			t.Fatalf("expected pass from staged snapshot, got err=%v\n%s", err, out)
		}
		if _, statErr := os.Stat(marker); statErr != nil {
			t.Fatalf("expected tygo to run: %v", statErr)
		}
	})

	t.Run("fails without mutating working tree when staged types are stale or unstaged", func(t *testing.T) {
		repoDir, fakeTygo, marker := initRepo(t)
		stageFile(t, repoDir, "internal/api/dto/items.go", v2DTO)
		// Even if working tree has updated generated types, forgetting git add must fail.
		wtPath := filepath.Join(repoDir, "web", "src", "types.generated.ts")
		if err := os.WriteFile(wtPath, []byte("// working tree untouched sentinel\n"), 0o644); err != nil {
			t.Fatalf("write wt file: %v", err)
		}

		out, err := runCheck(t, repoDir, fakeTygo, marker)
		if err == nil {
			t.Fatalf("expected failure on stale staged types, got success:\n%s", out)
		}
		if !strings.Contains(out, "make web-types") {
			t.Fatalf("expected actionable fix hint, got:\n%s", out)
		}
		gotWT, err := os.ReadFile(wtPath)
		if err != nil {
			t.Fatalf("read wt file: %v", err)
		}
		if string(gotWT) != "// working tree untouched sentinel\n" {
			t.Fatalf("check script mutated working tree file: got %q", string(gotWT))
		}
	})

	t.Run("fails when staged tygo.yaml renames output even if working tree was reverted", func(t *testing.T) {
		repoDir, fakeTygo, marker := initRepo(t)
		stageFile(t, repoDir, "web/tygo.yaml", "packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/types.renamed.generated.ts\"\n")
		// Revert working-tree web/tygo.yaml without staging; staged config must still fail.
		if err := os.WriteFile(filepath.Join(repoDir, "web/tygo.yaml"), []byte("packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/types.generated.ts\"\n"), 0o644); err != nil {
			t.Fatalf("revert wt tygo.yaml: %v", err)
		}

		out, err := runCheck(t, repoDir, fakeTygo, marker)
		if err == nil {
			t.Fatalf("expected failure for renamed staged output, got success:\n%s", out)
		}
		if !strings.Contains(out, "types.renamed.generated.ts") {
			t.Fatalf("expected missing renamed output in error, got:\n%s", out)
		}
	})

	t.Run("fails when a stale tracked generated file is no longer emitted", func(t *testing.T) {
		repoDir, fakeTygo, marker := initRepo(t)
		stageFile(t, repoDir, "web/src/types.stale.generated.ts", "// obsolete\n")

		out, err := runCheck(t, repoDir, fakeTygo, marker)
		if err == nil {
			t.Fatalf("expected failure for stale tracked generated file, got success:\n%s", out)
		}
		if !strings.Contains(out, "types.stale.generated.ts") {
			t.Fatalf("expected stale filename in error, got:\n%s", out)
		}
	})

	t.Run("refuses output_path traversal and paths outside web/src", func(t *testing.T) {
		for _, badPath := range []string{"../escape.ts", "web/src/../escape.generated.ts", "web/src/nested/types.generated.ts"} {
			t.Run(badPath, func(t *testing.T) {
				repoDir, fakeTygo, marker := initRepo(t)
				stageFile(t, repoDir, "web/tygo.yaml", "packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \""+badPath+"\"\n")

				out, err := runCheck(t, repoDir, fakeTygo, marker)
				if err == nil {
					t.Fatalf("expected refusal for %q, got success:\n%s", badPath, out)
				}
				if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
					t.Fatalf("tygo must not execute when output_path %q cannot be redirected safely", badPath)
				}
			})
		}
	})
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
