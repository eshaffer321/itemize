package main

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestStagedInputPathspecsCoverTygoPackages(t *testing.T) {
	root := findRepoRoot(t)
	tygoBytes, err := os.ReadFile(filepath.Join(root, "web", "tygo.yaml"))
	if err != nil {
		t.Fatalf("read web/tygo.yaml: %v", err)
	}
	var cfg struct {
		Packages []struct {
			Path         string   `yaml:"path"`
			IncludeFiles []string `yaml:"include_files"`
		} `yaml:"packages"`
	}
	if err := yaml.Unmarshal(tygoBytes, &cfg); err != nil {
		t.Fatalf("parse web/tygo.yaml: %v", err)
	}
	const modulePrefix = "github.com/eshaffer321/itemize/"
	for _, pkg := range cfg.Packages {
		relDir, ok := strings.CutPrefix(pkg.Path, modulePrefix)
		if !ok {
			t.Fatalf("unexpected tygo package path %q (want prefix %q)", pkg.Path, modulePrefix)
		}
		if len(pkg.IncludeFiles) == 0 {
			want := relDir + "/*.go"
			if !slices.Contains(stagedInputPathspecs, want) {
				t.Errorf("stagedInputPathspecs missing %q from web/tygo.yaml", want)
			}
			continue
		}
		for _, f := range pkg.IncludeFiles {
			want := relDir + "/" + f
			if !slices.Contains(stagedInputPathspecs, want) {
				t.Errorf("stagedInputPathspecs missing %q from web/tygo.yaml", want)
			}
		}
	}
}

func TestRewriteTygoConfigValidation(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "out")

	validYAML := []byte(`packages:
  - path: "github.com/eshaffer321/itemize/internal/api/dto"
    output_path: "web/src/types.generated.ts"
  - path: "github.com/eshaffer321/itemize/internal/application/status"
    output_path: "web/src/.dot.generated.ts"
`)
	rewritten, outputs, err := rewriteTygoConfig(validYAML, outDir)
	if err != nil {
		t.Fatalf("expected valid config to succeed, got %v", err)
	}
	if outputs["web/src/types.generated.ts"] != "types.generated.ts" ||
		outputs["web/src/.dot.generated.ts"] != ".dot.generated.ts" {
		t.Fatalf("unexpected outputs map: %v", outputs)
	}
	var decoded struct {
		Packages []struct {
			OutputPath string `yaml:"output_path"`
		} `yaml:"packages"`
	}
	if err := yaml.Unmarshal(rewritten, &decoded); err != nil {
		t.Fatalf("unmarshal rewritten YAML: %v", err)
	}
	if len(decoded.Packages) != 2 ||
		decoded.Packages[0].OutputPath != filepath.Join(outDir, "types.generated.ts") ||
		decoded.Packages[1].OutputPath != filepath.Join(outDir, ".dot.generated.ts") {
		t.Fatalf("unexpected rewritten output paths: %+v", decoded.Packages)
	}

	invalidCases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "unicode escaped slash traversal",
			yaml:    "packages:\n  - path: p\n    output_path: \"web/src/..\\u002fescape.generated.ts\"\n",
			wantErr: "unsupported output_path",
		},
		{
			name:    "plain traversal",
			yaml:    "packages:\n  - path: p\n    output_path: \"web/src/../escape.generated.ts\"\n",
			wantErr: "unsupported output_path",
		},
		{
			name:    "outside web/src",
			yaml:    "packages:\n  - path: p\n    output_path: \"../escape.generated.ts\"\n",
			wantErr: "unsupported output_path",
		},
		{
			name:    "nested path under web/src",
			yaml:    "packages:\n  - path: p\n    output_path: \"web/src/nested/types.generated.ts\"\n",
			wantErr: "unsupported output_path",
		},
		{
			name:    "backslash separator",
			yaml:    "packages:\n  - path: p\n    output_path: 'web/src/..\\escape.generated.ts'\n",
			wantErr: "unsupported output_path",
		},
		{
			name:    "wrong suffix",
			yaml:    "packages:\n  - path: p\n    output_path: \"web/src/types.ts\"\n",
			wantErr: "unsupported output_path",
		},
		{
			name:    "duplicate output_path",
			yaml:    "packages:\n  - path: p1\n    output_path: \"web/src/types.generated.ts\"\n  - path: p2\n    output_path: \"web/src/types.generated.ts\"\n",
			wantErr: "duplicate output_path",
		},
		{
			name:    "yaml merge key bypass",
			yaml:    "defaults: &d\n  output_path: \"../escape.generated.ts\"\npackages:\n  - <<: *d\n    path: p\n",
			wantErr: "merge keys",
		},
		{
			name:    "yaml alias scalar",
			yaml:    "out: &o \"../escape.generated.ts\"\npackages:\n  - path: p\n    output_path: *o\n",
			wantErr: "string scalar output_path",
		},
		{
			name:    "missing packages",
			yaml:    "type_mappings: {}\n",
			wantErr: "no packages entries",
		},
		{
			name:    "invalid yaml syntax",
			yaml:    "packages: [\n",
			wantErr: "parse staged web/tygo.yaml",
		},
		{
			name:    "non-mapping root",
			yaml:    "- item\n",
			wantErr: "must be a YAML mapping",
		},
		{
			name:    "root merge key",
			yaml:    "<<: {packages: []}\n",
			wantErr: "merge keys",
		},
		{
			name:    "non-mapping package entry",
			yaml:    "packages:\n  - not-a-mapping\n",
			wantErr: "must be a YAML mapping",
		},
		{
			name:    "duplicate output_path key in same package",
			yaml:    "packages:\n  - path: p\n    output_path: \"web/src/a.generated.ts\"\n    output_path: \"web/src/b.generated.ts\"\n",
			wantErr: "duplicate output_path",
		},
		{
			name:    "duplicate packages key",
			yaml:    "packages:\n  - path: p\n    output_path: \"web/src/a.generated.ts\"\npackages:\n  - path: p2\n    output_path: \"web/src/b.generated.ts\"\n",
			wantErr: "duplicate packages key",
		},
		{
			name:    "bare dot-generated filename",
			yaml:    "packages:\n  - path: p\n    output_path: \"web/src/.generated.ts\"\n",
			wantErr: "unsupported output_path",
		},
		{
			name:    "non-canonical double slash",
			yaml:    "packages:\n  - path: p\n    output_path: \"web/src//types.generated.ts\"\n",
			wantErr: "unsupported output_path",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := rewriteTygoConfig([]byte(tc.yaml), outDir)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestIndexAndBatchParsingHelpers(t *testing.T) {
	t.Run("parseStagedIndexOutput handles valid and malformed records", func(t *testing.T) {
		entries, err := parseStagedIndexOutput([]byte("100644 deadbeef 0\tweb/tygo.yaml\x00"))
		if err != nil || entries["web/tygo.yaml"].oid != "deadbeef" {
			t.Fatalf("got entries=%v err=%v", entries, err)
		}
		if _, err := parseStagedIndexOutput([]byte("missing-tab\x00")); err == nil {
			t.Fatal("expected missing tab error")
		}
		if _, err := parseStagedIndexOutput([]byte("100644 deadbeef\tweb/tygo.yaml\x00")); err == nil {
			t.Fatal("expected bad metadata field count error")
		}
		if _, err := parseStagedIndexOutput([]byte("100644 deadbeef 2\tweb/tygo.yaml\x00")); err == nil || !strings.Contains(err.Error(), "unmerged") {
			t.Fatalf("expected unmerged stage error, got %v", err)
		}
	})

	t.Run("readBatchBlob handles valid and malformed batch streams", func(t *testing.T) {
		got, err := readBatchBlob(bufio.NewReader(strings.NewReader("abc blob 5\nhello\n")), "f.txt")
		if err != nil || string(got) != "hello" {
			t.Fatalf("got %q err=%v", got, err)
		}
		for _, stream := range []string{
			"",
			"abc missing\n",
			"abc blob -1\n",
			"abc blob 5\nhi",
			"abc blob 5\nhelloX",
		} {
			if _, err := readBatchBlob(bufio.NewReader(strings.NewReader(stream)), "f.txt"); err == nil {
				t.Fatalf("expected error for batch stream %q", stream)
			}
		}
	})

	t.Run("safeSnapshotPath rejects traversal outside snapshot root", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "snap")
		if got, err := safeSnapshotPath(root, "web/tygo.yaml"); err != nil || got != filepath.Join(root, "web", "tygo.yaml") {
			t.Fatalf("got %q err=%v", got, err)
		}
		if _, err := safeSnapshotPath(root, "../escape"); err == nil || !strings.Contains(err.Error(), "unsafe index path") {
			t.Fatalf("expected unsafe path error, got %v", err)
		}
	})
}

func TestRunEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake tygo helper uses POSIX sh")
	}

	// Build a tiny Go fake-tygo binary or POSIX sh helper that parses rewritten
	// YAML output_path values and writes deterministic content derived from
	// internal/api/dto/items.go in its working directory (the snapshot dir).
	fakeTygo := filepath.Join(t.TempDir(), "fake-tygo.sh")
	fakeScript := `#!/usr/bin/env sh
set -eu
touch "$FAKE_TYGO_MARKER"
cfg=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--config" ]; then
    cfg="$2"
    shift 2
  else
    shift
  fi
done
# Read double-quoted output_path values produced by rewriteTygoConfig.
sed -n 's/^[[:space:]]*output_path:[[:space:]]*"\([^"]*\)"[[:space:]]*$/\1/p' "$cfg" | while IFS= read -r out; do
  printf '// generated from:\n' > "$out"
  cat internal/api/dto/items.go >> "$out"
done
`
	if err := os.WriteFile(fakeTygo, []byte(fakeScript), 0o755); err != nil {
		t.Fatalf("write fake tygo: %v", err)
	}

	// Strip inherited GIT_* env vars (set when go test runs inside a git hook)
	// and disable global/system gitconfig.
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

	// Run git commands inside isolated temp repos with clean env.
	runGit := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = cleanGitEnv()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	const v1DTO = "package dto\ntype Item struct{ Name string }\n"
	const v2DTO = "package dto\ntype Item struct{ SKU string }\n"

	initRepo := func(t *testing.T) (repoDir, markerFile string) {
		t.Helper()
		repoDir = t.TempDir()
		runGit(t, repoDir, "init", "-q")
		runGit(t, repoDir, "config", "user.email", "test@example.com")
		runGit(t, repoDir, "config", "user.name", "Test User")

		mustWrite := func(rel, content string) {
			t.Helper()
			full := filepath.Join(repoDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", full, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", full, err)
			}
		}

		mustWrite("internal/api/dto/items.go", v1DTO)
		mustWrite("internal/api/dto/items_test.go", "package dto\n")
		mustWrite("README.md", "hello\n")
		mustWrite("web/tygo.yaml", "packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/types.generated.ts\"\n")
		mustWrite("web/src/types.generated.ts", "// generated from:\n"+v1DTO)

		runGit(t, repoDir, "add", ".")
		runGit(t, repoDir, "commit", "-q", "-m", "init")
		return repoDir, filepath.Join(t.TempDir(), "tygo-ran")
	}

	stageFile := func(t *testing.T, repoDir, rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		runGit(t, repoDir, "add", rel)
	}

	// Note: run() calls git directly without stripping process GIT_* env, so
	// ensure tests scrub any inherited GIT_* vars from the test process while
	// executing (e.g. when go test runs inside a git pre-commit hook).
	scrubProcessGitEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, ok := strings.Cut(kv, "=")
			if ok && strings.HasPrefix(k, "GIT_") {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
		t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
		t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	}

	invokeRun := func(t *testing.T, repoDir, marker string) (string, string, error) {
		t.Helper()
		scrubProcessGitEnv(t)
		t.Setenv("FAKE_TYGO_MARKER", marker)
		var outBuf, errBuf bytes.Buffer
		err := run(repoDir, []string{fakeTygo}, &outBuf, &errBuf)
		return outBuf.String(), errBuf.String(), err
	}

	t.Run("returns exit 2 with usage when tygo command is omitted", func(t *testing.T) {
		var outBuf, errBuf bytes.Buffer
		err := run(t.TempDir(), nil, &outBuf, &errBuf)
		if err == nil || !strings.Contains(err.Error(), "exit status 2") {
			t.Fatalf("err = %v, want exit status 2", err)
		}
		if !strings.Contains(errBuf.String(), "usage:") {
			t.Fatalf("stderr = %q, want usage", errBuf.String())
		}
	})

	t.Run("skips without running tygo when only unrelated or dto test files are staged", func(t *testing.T) {
		repoDir, marker := initRepo(t)
		stageFile(t, repoDir, "README.md", "updated\n")
		stageFile(t, repoDir, "internal/api/dto/items_test.go", "package dto // test\n")

		stdout, stderr, err := invokeRun(t, repoDir, marker)
		if err != nil {
			t.Fatalf("expected skip, got err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatal("expected tygo not to run for unrelated/test staged files")
		}
	})

	t.Run("passes from raw staged snapshot ignoring unstaged DTO, config, generated file, and gitattributes", func(t *testing.T) {
		repoDir, marker := initRepo(t)
		stageFile(t, repoDir, "internal/api/dto/items.go", v2DTO)
		stageFile(t, repoDir, "web/src/types.generated.ts", "// generated from:\n"+v2DTO)

		// Include an executable file (100755) and a dot-prefixed generated output
		// to cover executable blob export and dot-prefixed file verification.
		execPath := filepath.Join(repoDir, "scripts", "helper.sh")
		if err := os.MkdirAll(filepath.Dir(execPath), 0o755); err != nil {
			t.Fatalf("mkdir helper: %v", err)
		}
		if err := os.WriteFile(execPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		runGit(t, repoDir, "add", "scripts/helper.sh")
		stageFile(t, repoDir, "web/tygo.yaml", "packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/types.generated.ts\"\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/.dot.generated.ts\"\n")
		stageFile(t, repoDir, "web/src/.dot.generated.ts", "// generated from:\n"+v2DTO)

		// Unstaged working-tree edits (including conflicting CRLF .gitattributes
		// and different working-tree generated file bytes) must not affect check.
		for rel, content := range map[string]string{
			"internal/api/dto/items.go":  "package dto\ntype Unstaged struct{}\n",
			"web/tygo.yaml":              "output_path: \"../bad.ts\"\n",
			"web/src/types.generated.ts": "// unstaged working tree divergence\n",
			".gitattributes":             "*.generated.ts text eol=crlf\n",
		} {
			if err := os.WriteFile(filepath.Join(repoDir, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
				t.Fatalf("write unstaged %s: %v", rel, err)
			}
		}

		stdout, stderr, err := invokeRun(t, repoDir, marker)
		if err != nil {
			t.Fatalf("expected pass from raw staged snapshot, got err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		if _, statErr := os.Stat(marker); statErr != nil {
			t.Fatalf("expected tygo to run: %v", statErr)
		}
	})

	t.Run("includes skip-worktree index entries in staged snapshot", func(t *testing.T) {
		repoDir, marker := initRepo(t)
		stageFile(t, repoDir, "internal/api/dto/items.go", v2DTO)
		stageFile(t, repoDir, "web/src/types.generated.ts", "// generated from:\n"+v2DTO)
		// Mark web/tygo.yaml skip-worktree and remove it from the working tree
		// (as sparse-checkout does); raw index export must still include it.
		runGit(t, repoDir, "update-index", "--skip-worktree", "web/tygo.yaml")
		if err := os.Remove(filepath.Join(repoDir, "web", "tygo.yaml")); err != nil {
			t.Fatalf("remove skip-worktree file: %v", err)
		}

		stdout, stderr, err := invokeRun(t, repoDir, marker)
		if err != nil {
			t.Fatalf("expected skip-worktree snapshot to pass, got err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
	})

	t.Run("fails without mutating working tree when staged types are stale", func(t *testing.T) {
		repoDir, marker := initRepo(t)
		stageFile(t, repoDir, "internal/api/dto/items.go", v2DTO)
		wtPath := filepath.Join(repoDir, "web", "src", "types.generated.ts")
		if err := os.WriteFile(wtPath, []byte("// working tree untouched sentinel\n"), 0o644); err != nil {
			t.Fatalf("write sentinel: %v", err)
		}

		_, stderr, err := invokeRun(t, repoDir, marker)
		if err == nil {
			t.Fatal("expected failure on stale staged types")
		}
		if !strings.Contains(stderr, "make web-types") {
			t.Fatalf("expected actionable fix hint in stderr, got %q", stderr)
		}
		gotWT, err := os.ReadFile(wtPath)
		if err != nil {
			t.Fatalf("read wt file: %v", err)
		}
		if string(gotWT) != "// working tree untouched sentinel\n" {
			t.Fatalf("check mutated working tree file: got %q", string(gotWT))
		}
	})

	t.Run("fails when staged generated file is a symlink", func(t *testing.T) {
		repoDir, marker := initRepo(t)
		targetPath := filepath.Join(repoDir, "external.ts")
		if err := os.WriteFile(targetPath, []byte("// generated from:\n"+v1DTO), 0o644); err != nil {
			t.Fatalf("write external target: %v", err)
		}
		genPath := filepath.Join(repoDir, "web", "src", "types.generated.ts")
		if err := os.Remove(genPath); err != nil {
			t.Fatalf("remove gen file: %v", err)
		}
		if err := os.Symlink(targetPath, genPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		runGit(t, repoDir, "add", "web/src/types.generated.ts")

		_, stderr, err := invokeRun(t, repoDir, marker)
		if err == nil {
			t.Fatal("expected symlink generated file to fail")
		}
		if !strings.Contains(stderr, "must be a regular file") {
			t.Fatalf("expected regular-file error in stderr, got %q", stderr)
		}
	})

	t.Run("fails when staged tygo.yaml renames output even if working tree was reverted", func(t *testing.T) {
		repoDir, marker := initRepo(t)
		stageFile(t, repoDir, "web/tygo.yaml", "packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/types.renamed.generated.ts\"\n")
		if err := os.WriteFile(filepath.Join(repoDir, "web", "tygo.yaml"), []byte("packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/types.generated.ts\"\n"), 0o644); err != nil {
			t.Fatalf("revert wt tygo.yaml: %v", err)
		}

		_, stderr, err := invokeRun(t, repoDir, marker)
		if err == nil {
			t.Fatal("expected failure for renamed staged output")
		}
		if !strings.Contains(stderr, "web/src/types.renamed.generated.ts") {
			t.Fatalf("expected missing renamed output in stderr, got %q", stderr)
		}
	})

	t.Run("fails for stale dot-prefixed and nested tracked generated files", func(t *testing.T) {
		for _, stalePath := range []string{
			"web/src/types.stale.generated.ts",
			"web/src/.dot-stale.generated.ts",
			"web/src/nested/obsolete.generated.ts",
		} {
			t.Run(stalePath, func(t *testing.T) {
				repoDir, marker := initRepo(t)
				stageFile(t, repoDir, stalePath, "// obsolete\n")

				_, stderr, err := invokeRun(t, repoDir, marker)
				if err == nil {
					t.Fatalf("expected failure for stale %s", stalePath)
				}
				if !strings.Contains(stderr, stalePath) {
					t.Fatalf("expected %q in stderr, got %q", stalePath, stderr)
				}
			})
		}
	})

	t.Run("refuses missing or symlinked staged web/tygo.yaml", func(t *testing.T) {
		repoDir, marker := initRepo(t)
		runGit(t, repoDir, "rm", "-q", "web/tygo.yaml")
		if _, _, err := invokeRun(t, repoDir, marker); err == nil || !strings.Contains(err.Error(), "staged web/tygo.yaml is missing") {
			t.Fatalf("expected missing tygo.yaml error, got %v", err)
		}

		repoDir2, marker2 := initRepo(t)
		cfgPath := filepath.Join(repoDir2, "web", "tygo.yaml")
		target := filepath.Join(repoDir2, "other.yaml")
		if err := os.WriteFile(target, []byte("packages: []\n"), 0o644); err != nil {
			t.Fatalf("write target: %v", err)
		}
		if err := os.Remove(cfgPath); err != nil {
			t.Fatalf("remove cfg: %v", err)
		}
		if err := os.Symlink(target, cfgPath); err != nil {
			t.Fatalf("symlink cfg: %v", err)
		}
		runGit(t, repoDir2, "add", "web/tygo.yaml")
		if _, _, err := invokeRun(t, repoDir2, marker2); err == nil || !strings.Contains(err.Error(), "must be a regular file") {
			t.Fatalf("expected regular-file error for symlinked tygo.yaml, got %v", err)
		}
	})

	t.Run("fails cleanly when tygo exits non-zero or fails to emit expected file", func(t *testing.T) {
		repoDir, _ := initRepo(t)
		stageFile(t, repoDir, "internal/api/dto/items.go", v2DTO)
		scrubProcessGitEnv(t)

		var outBuf, errBuf bytes.Buffer
		if err := run(repoDir, []string{"/usr/bin/false"}, &outBuf, &errBuf); err == nil || !strings.Contains(err.Error(), "run tygo") {
			t.Fatalf("expected run tygo error, got %v", err)
		}

		noopTygo := filepath.Join(t.TempDir(), "noop.sh")
		if err := os.WriteFile(noopTygo, []byte("#!/usr/bin/env sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write noop: %v", err)
		}
		outBuf.Reset()
		errBuf.Reset()
		if err := run(repoDir, []string{noopTygo}, &outBuf, &errBuf); err == nil || !strings.Contains(errBuf.String(), "was not produced by tygo") {
			t.Fatalf("expected missing output error, got err=%v stderr=%q", err, errBuf.String())
		}
	})

	t.Run("cleans up git cat-file without hanging on early export failure", func(t *testing.T) {
		repoDir, _ := initRepo(t)
		scrubProcessGitEnv(t)
		// Empty entries is a clean no-op.
		if err := exportRawIndexBlobs(repoDir, map[string]indexEntry{}, t.TempDir()); err != nil {
			t.Fatalf("empty entries export failed: %v", err)
		}
		// Trigger an early write error by pointing snapshotDir at a regular file
		// so MkdirAll fails while git cat-file still has buffered entries.
		entries, err := readStagedIndex(repoDir)
		if err != nil {
			t.Fatalf("readStagedIndex: %v", err)
		}
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		if err := exportRawIndexBlobs(repoDir, entries, blocker); err == nil {
			t.Fatal("expected export failure when snapshotDir is a file")
		}
	})

	t.Run("refuses decoded YAML escape traversal before running tygo", func(t *testing.T) {
		repoDir, marker := initRepo(t)
		stageFile(t, repoDir, "web/tygo.yaml", "packages:\n  - path: \"github.com/eshaffer321/itemize/internal/api/dto\"\n    output_path: \"web/src/..\\u002fescape.generated.ts\"\n")

		_, _, err := invokeRun(t, repoDir, marker)
		if err == nil {
			t.Fatal("expected refusal for unicode-escaped traversal")
		}
		if !strings.Contains(err.Error(), "unsupported output_path") {
			t.Fatalf("err = %q, want substring %q", err.Error(), "unsupported output_path")
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatal("tygo must not run when output_path is rejected")
		}
	})
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root")
		}
		dir = parent
	}
}
