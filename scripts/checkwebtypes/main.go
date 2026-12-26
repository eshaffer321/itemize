// Command checkwebtypes verifies that staged TypeScript API DTO files under
// web/src/ match `make web-types` output generated strictly from the staged git
// index snapshot, without modifying any working-tree files.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// stagedInputPathspecs lists every git pathspec that can affect or represent
// tygo's generated TypeScript outputs.
var stagedInputPathspecs = []string{
	"internal/api/dto/*.go",
	":(exclude)internal/api/dto/*_test.go",
	"internal/application/status/wire.go",
	"internal/infrastructure/credentials/wire.go",
	"internal/application/unmatched/wire.go",
	"internal/application/learn/wire.go",
	"internal/application/sync/wire.go",
	"internal/application/targets/wire.go",
	"web/tygo.yaml",
	"web/src/*.generated.ts",
}

type indexEntry struct {
	mode string
	oid  string
}

func main() {
	if err := run(".", os.Args[1:], os.Stdout, os.Stderr); err != nil {
		var exitErr *exitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.code)
		}
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type exitError struct {
	code int
}

func (e *exitError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

func run(repoDir string, tygoCmd []string, stdout, stderr io.Writer) error {
	if len(tygoCmd) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: checkwebtypes <tygo-command> [args...]")
		return &exitError{code: 2}
	}

	stagedInputs, err := stagedChangedPaths(repoDir)
	if err != nil {
		return err
	}
	if len(stagedInputs) == 0 {
		_, _ = fmt.Fprintln(stdout, "No staged web-type inputs to check.")
		return nil
	}

	_, _ = fmt.Fprintln(stdout, "Checking staged web TypeScript API types...")

	entries, err := readStagedIndex(repoDir)
	if err != nil {
		return err
	}

	tygoEntry, ok := entries["web/tygo.yaml"]
	if !ok {
		return errors.New("refusing to run tygo: staged web/tygo.yaml is missing")
	}
	if !isRegularMode(tygoEntry.mode) {
		return fmt.Errorf("refusing to run tygo: staged web/tygo.yaml must be a regular file (got mode %s)", tygoEntry.mode)
	}

	tmpDir, err := os.MkdirTemp("", "itemize-web-types-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	snapshotDir := filepath.Join(tmpDir, "repo")
	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(snapshotDir, 0o755); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}

	if err := exportRawIndexBlobs(repoDir, entries, snapshotDir); err != nil {
		return err
	}

	rawConfig, err := os.ReadFile(filepath.Join(snapshotDir, "web", "tygo.yaml"))
	if err != nil {
		return fmt.Errorf("read staged web/tygo.yaml: %w", err)
	}

	rewrittenConfig, expectedOutputs, err := rewriteTygoConfig(rawConfig, outDir)
	if err != nil {
		return err
	}

	cfgPath := filepath.Join(tmpDir, "tygo.yaml")
	if err := os.WriteFile(cfgPath, rewrittenConfig, 0o600); err != nil {
		return fmt.Errorf("write temp tygo config: %w", err)
	}

	args := make([]string, 0, len(tygoCmd)+2)
	args = append(args, tygoCmd[1:]...)
	args = append(args, "generate", "--config", cfgPath)
	cmd := exec.Command(tygoCmd[0], args...)
	cmd.Dir = snapshotDir
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run tygo: %w", err)
	}

	drift := false
	expectedPaths := make([]string, 0, len(expectedOutputs))
	for relPath := range expectedOutputs {
		expectedPaths = append(expectedPaths, relPath)
	}
	sort.Strings(expectedPaths)

	for _, relPath := range expectedPaths {
		base := expectedOutputs[relPath]
		generatedBytes, err := os.ReadFile(filepath.Join(outDir, base))
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "Expected generated file %s was not produced by tygo: %v\n", relPath, err)
			drift = true
			continue
		}

		entry, exists := entries[relPath]
		if !exists {
			_, _ = fmt.Fprintf(stderr, "Generated file %s is missing from staged files.\n", relPath)
			drift = true
			continue
		}
		if !isRegularMode(entry.mode) {
			_, _ = fmt.Fprintf(stderr, "Staged generated file %s must be a regular file (got mode %s).\n", relPath, entry.mode)
			drift = true
			continue
		}

		stagedBytes, err := os.ReadFile(filepath.Join(snapshotDir, filepath.FromSlash(relPath)))
		if err != nil {
			return fmt.Errorf("read staged snapshot %s: %w", relPath, err)
		}
		if !bytes.Equal(stagedBytes, generatedBytes) {
			_, _ = fmt.Fprintf(stderr, "Staged generated file %s differs from tygo output.\n", relPath)
			drift = true
		}
	}

	stagedPaths := make([]string, 0, len(entries))
	for p := range entries {
		stagedPaths = append(stagedPaths, p)
	}
	sort.Strings(stagedPaths)
	for _, p := range stagedPaths {
		if !strings.HasPrefix(p, "web/src/") || !strings.HasSuffix(p, ".generated.ts") {
			continue
		}
		if _, ok := expectedOutputs[p]; !ok {
			_, _ = fmt.Fprintf(stderr, "Staged generated file %s is no longer produced by web/tygo.yaml.\n", p)
			drift = true
		}
	}

	if drift {
		_, _ = fmt.Fprintln(stderr, "Staged TypeScript API types are out of date with Go DTOs.")
		_, _ = fmt.Fprintln(stderr, "Run: make web-types && git add web/src/*.generated.ts")
		return &exitError{code: 1}
	}

	_, _ = fmt.Fprintln(stdout, "Staged web TypeScript API types are up to date!")
	return nil
}

func stagedChangedPaths(repoDir string) ([]string, error) {
	args := append([]string{"diff", "--cached", "--name-only", "-z", "--"}, stagedInputPathspecs...)
	cmd := exec.Command("git", args...)
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff --cached: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	parts := bytes.Split(out, []byte{0})
	paths := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			paths = append(paths, string(p))
		}
	}
	return paths, nil
}

func readStagedIndex(repoDir string) (map[string]indexEntry, error) {
	cmd := exec.Command("git", "ls-files", "--stage", "-z")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files --stage: %w", err)
	}
	return parseStagedIndexOutput(out)
}

func parseStagedIndexOutput(out []byte) (map[string]indexEntry, error) {
	entries := make(map[string]indexEntry)
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, rawPath, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			return nil, fmt.Errorf("unexpected git ls-files record: %q", string(rec))
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 3 {
			return nil, fmt.Errorf("unexpected git ls-files metadata: %q", string(meta))
		}
		mode, oid, stage := fields[0], fields[1], fields[2]
		relPath := string(rawPath)
		if stage != "0" {
			return nil, fmt.Errorf("unmerged index entry for %s (stage %s)", relPath, stage)
		}
		entries[relPath] = indexEntry{mode: mode, oid: oid}
	}
	return entries, nil
}

func isRegularMode(mode string) bool {
	return mode == "100644" || mode == "100755"
}

func readBatchBlob(reader *bufio.Reader, relPath string) ([]byte, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read git cat-file header for %s: %w", relPath, err)
	}
	header = strings.TrimSuffix(header, "\n")
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[1] != "blob" {
		return nil, fmt.Errorf("unexpected git cat-file header for %s: %q", relPath, header)
	}
	size, err := strconv.Atoi(fields[2])
	if err != nil || size < 0 {
		return nil, fmt.Errorf("invalid blob size for %s: %q", relPath, header)
	}
	content := make([]byte, size)
	if _, err := io.ReadFull(reader, content); err != nil {
		return nil, fmt.Errorf("read blob content for %s: %w", relPath, err)
	}
	delim, err := reader.ReadByte()
	if err != nil || delim != '\n' {
		return nil, fmt.Errorf("missing blob delimiter for %s", relPath)
	}
	return content, nil
}

func safeSnapshotPath(cleanSnapshot, relPath string) (string, error) {
	dst := filepath.Join(cleanSnapshot, filepath.FromSlash(relPath))
	relCheck, err := filepath.Rel(cleanSnapshot, dst)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("refusing to export unsafe index path %q", relPath)
	}
	return dst, nil
}

func exportRawIndexBlobs(repoDir string, entries map[string]indexEntry, snapshotDir string) error {
	paths := make([]string, 0, len(entries))
	for p, entry := range entries {
		if isRegularMode(entry.mode) {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return nil
	}

	var stdinBuf bytes.Buffer
	for _, p := range paths {
		stdinBuf.WriteString(entries[p].oid)
		stdinBuf.WriteByte('\n')
	}

	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = repoDir
	cmd.Stdin = &stdinBuf
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("git cat-file stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start git cat-file --batch: %w", err)
	}
	waited := false
	stopChild := func() {
		if !waited {
			waited = true
			_ = stdoutPipe.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		}
	}
	defer stopChild()

	reader := bufio.NewReader(stdoutPipe)
	cleanSnapshot := filepath.Clean(snapshotDir)
	for _, relPath := range paths {
		content, err := readBatchBlob(reader, relPath)
		if err != nil {
			stopChild()
			return fmt.Errorf("%w (%s)", err, strings.TrimSpace(stderrBuf.String()))
		}
		dst, err := safeSnapshotPath(cleanSnapshot, relPath)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("mkdir for %s: %w", relPath, err)
		}
		perm := os.FileMode(0o644)
		if entries[relPath].mode == "100755" {
			perm = 0o755
		}
		if err := os.WriteFile(dst, content, perm); err != nil {
			return fmt.Errorf("write snapshot %s: %w", relPath, err)
		}
	}

	waited = true
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git cat-file --batch: %w (%s)", err, strings.TrimSpace(stderrBuf.String()))
	}
	return nil
}

// rewriteTygoConfig parses YAML, validates every package's decoded output_path
// as a single-segment web/src/<name>.generated.ts path, rewrites output_path to
// outDir, and returns the serialized YAML along with a map of
// "web/src/<base>" -> "<base>".
func rewriteTygoConfig(raw []byte, outDir string) ([]byte, map[string]string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse staged web/tygo.yaml: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil, errors.New("refusing to run tygo: staged web/tygo.yaml must be a YAML mapping")
	}

	root := doc.Content[0]
	var packagesNode *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Kind == yaml.ScalarNode && k.Value == "<<" {
			return nil, nil, errors.New("refusing to run tygo: YAML merge keys are not supported in web/tygo.yaml")
		}
		if k.Kind == yaml.ScalarNode && k.Value == "packages" {
			if packagesNode != nil {
				return nil, nil, errors.New("refusing to run tygo: duplicate packages key in web/tygo.yaml")
			}
			packagesNode = v
		}
	}
	if packagesNode == nil || packagesNode.Kind != yaml.SequenceNode || len(packagesNode.Content) == 0 {
		return nil, nil, errors.New("refusing to run tygo: no packages entries found in staged web/tygo.yaml")
	}

	expectedOutputs := make(map[string]string, len(packagesNode.Content))
	for idx, pkgNode := range packagesNode.Content {
		if pkgNode.Kind != yaml.MappingNode {
			return nil, nil, fmt.Errorf("refusing to run tygo: packages[%d] must be a YAML mapping", idx)
		}
		var outVal *yaml.Node
		for i := 0; i+1 < len(pkgNode.Content); i += 2 {
			k, v := pkgNode.Content[i], pkgNode.Content[i+1]
			if k.Kind == yaml.ScalarNode && k.Value == "<<" {
				return nil, nil, fmt.Errorf("refusing to run tygo: YAML merge keys are not supported in packages[%d]", idx)
			}
			if k.Kind == yaml.ScalarNode && k.Value == "output_path" {
				if outVal != nil {
					return nil, nil, fmt.Errorf("refusing to run tygo: duplicate output_path in packages[%d]", idx)
				}
				outVal = v
			}
		}
		if outVal == nil || outVal.Kind != yaml.ScalarNode {
			return nil, nil, fmt.Errorf("refusing to run tygo: packages[%d] must have a string scalar output_path", idx)
		}

		base, err := validateOutputPath(outVal.Value)
		if err != nil {
			return nil, nil, fmt.Errorf("refusing to run tygo: packages[%d] unsupported output_path %q: %w", idx, outVal.Value, err)
		}
		relPath := "web/src/" + base
		if _, dup := expectedOutputs[relPath]; dup {
			return nil, nil, fmt.Errorf("refusing to run tygo: duplicate output_path %q in web/tygo.yaml", relPath)
		}
		expectedOutputs[relPath] = base

		outVal.Kind = yaml.ScalarNode
		outVal.Tag = "!!str"
		outVal.Style = yaml.DoubleQuotedStyle
		outVal.Value = filepath.Join(outDir, base)
	}

	outBytes, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, nil, fmt.Errorf("serialize temp tygo config: %w", err)
	}
	return outBytes, expectedOutputs, nil
}

func validateOutputPath(decoded string) (string, error) {
	if strings.ContainsAny(decoded, "\\\x00") {
		return "", errors.New("must not contain backslashes or NUL bytes")
	}
	if !strings.HasPrefix(decoded, "web/src/") {
		return "", errors.New("must be under web/src/")
	}
	base := strings.TrimPrefix(decoded, "web/src/")
	if base == "" || base == "." || base == ".." || strings.Contains(base, "/") {
		return "", errors.New("must be a single-segment filename directly under web/src/")
	}
	if path.Clean(decoded) != decoded {
		return "", errors.New("must be a clean canonical path")
	}
	if !strings.HasSuffix(base, ".generated.ts") || base == ".generated.ts" {
		return "", errors.New("must end with <name>.generated.ts")
	}
	return base, nil
}
