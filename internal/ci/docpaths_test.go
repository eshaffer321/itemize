package ci_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// historicalDocs lists non-design Markdown files under docs/ that intentionally
// record point-in-time evaluations, historical fixes, or companion-repo notes
// whose referenced paths may no longer exist in this repository.
var historicalDocs = map[string]bool{
	"docs/bug-fixes.md":                       true,
	"docs/decisions-api-evaluation.md":        true,
	"docs/LOGGER_ROLLOUT.md":                  true,
	"docs/costco-go-logger-injection.md":      true,
	"docs/walmart-client-logger-injection.md": true,
}

const (
	currentModulePrefix = "github.com/eshaffer321/itemize/"
	legacyModuleName    = "github.com/eshaffer321/monarchmoney-sync-backend"
)

var (
	// Matches repo-relative paths rooted at internal/, cmd/, scripts/, or docs/
	// with an optional ./ prefix. Brace lists like {a,b} may contain commas,
	// while commas outside braces terminate the match. The preceding character
	// (if any) must not be part of a larger identifier or path (so external
	// module paths like github.com/eshaffer321/costco-go/cmd/costco-cli are not
	// matched here).
	localPathPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_./-])(\./)?((?:internal|cmd|scripts|docs)/(?:[A-Za-z0-9_./<>\[\]*:-]|\{[A-Za-z0-9_.,-]+\})+)`)

	// Matches Go module import references for this repository (excluding web URLs).
	itemizeImportPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_./:-])github\.com/eshaffer321/itemize/([A-Za-z0-9_./<>{}\[\]*@-]+)`)

	// Matches inline Markdown links [label](destination) with optional angle
	// brackets and optional CommonMark link title.
	markdownLinkPattern = regexp.MustCompile(`\[[^\]]*\]\(\s*(?:<([^>\n]+)>|([^)\s]+))(?:\s+(?:"[^"]*"|'[^']*'|\([^)]*\)))?\s*\)`)

	// Matches reference-style Markdown link definitions: [label]: destination.
	markdownRefDefPattern = regexp.MustCompile(`^\s{0,3}\[[^\]]+\]:\s*<?([^\s>]+)>?`)

	// Matches optional :line or :start-end suffixes on file paths.
	lineSuffixPattern = regexp.MustCompile(`:\d+(?:-\d+)?$`)

	// Matches braced path lists such as internal/adapters/clients/{openai,anthropic}.
	braceGroupPattern = regexp.MustCompile(`^(.*)\{([^{}]+)\}(.*)$`)

	webURLPattern = regexp.MustCompile(`https?://[^\s)\]>"'` + "`" + `]+`)
)

type docPathFinding struct {
	DocPath string
	Line    int
	Ref     string
	Reason  string
}

func (f docPathFinding) String() string {
	return fmt.Sprintf("%s:%d: %s (%s)", f.DocPath, f.Line, f.Ref, f.Reason)
}

// TestDocPaths_ActiveDocs fails when any active (non-design, non-historical)
// documentation file references a repo path, Go import, or relative Markdown
// link that does not exist.
func TestDocPaths_ActiveDocs(t *testing.T) {
	root := repoRoot(t)

	docs, err := collectActiveDocs(root)
	if err != nil {
		t.Fatalf("collect active docs: %v", err)
	}
	if len(docs) == 0 {
		t.Fatal("expected at least one active documentation file to check")
	}

	var findings []docPathFinding
	for _, relPath := range docs {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relPath)))
		if err != nil {
			t.Fatalf("read %s: %v", relPath, err)
		}
		findings = append(findings, checkDocContent(root, relPath, string(data))...)
	}

	if len(findings) > 0 {
		var b strings.Builder
		b.WriteString("active docs contain broken repo paths or imports:\n")
		for _, f := range findings {
			b.WriteString("  - ")
			b.WriteString(f.String())
			b.WriteByte('\n')
		}
		t.Fatal(b.String())
	}
}

func TestDocPaths_Scanner(t *testing.T) {
	outer := t.TempDir()
	mustWriteFile(t, filepath.Join(outer, "outside.md"), "# Outside checkout\n")
	root := filepath.Join(outer, "repo")
	mustMkdirAll(t, filepath.Join(root, "internal/adapters/providers/homedepot"))
	mustMkdirAll(t, filepath.Join(root, "internal/adapters/clients/openai"))
	mustMkdirAll(t, filepath.Join(root, "internal/adapters/clients/anthropic"))
	mustMkdirAll(t, filepath.Join(root, "cmd/itemize"))
	mustMkdirAll(t, filepath.Join(root, "docs"))
	mustWriteFile(t, filepath.Join(root, "internal/adapters/providers/types.go"), "package providers\n")
	mustWriteFile(t, filepath.Join(root, "internal/adapters/providers/homedepot/provider.go"), "package homedepot\n")
	mustWriteFile(t, filepath.Join(root, "docs/providers.md"), "# Providers\n")

	t.Run("accepts valid paths, imports, placeholders, external modules, and URLs", func(t *testing.T) {
		content := strings.Join([]string{
			"# Valid Doc",
			"See `internal/adapters/providers/types.go:10-20` and `internal/adapters/providers/<name>/`.",
			"Clients: `internal/adapters/clients/{openai,anthropic}`.",
			"Install: `go install github.com/eshaffer321/itemize/cmd/itemize@latest`.",
			"Test: `go test ./internal/adapters/providers/homedepot/... -v`.",
			"External: `go install github.com/eshaffer321/costco-go/cmd/costco-cli@latest`.",
			"Web URL: https://github.com/eshaffer321/itemize/releases",
			"Link: [Providers](providers.md#homedepot) and [Types](../internal/adapters/providers/types.go).",
			"Code-label link: [`internal/adapters/providers/types.go`](../internal/adapters/providers/types.go).",
			"Inline code example link: `[label](target-not-a-file.md)` and `` `[ref-code]: missing-code.md` ``.",
			"Double backslash before code span: \\\\`[not-a-link](even-bs-not-a-file.md)`",
			"Multiline code span: `",
			"[multiline-label](multiline-not-a-file.md)",
			"`",
			`Titled link: [Providers](providers.md "Retailer guide") and [Angle](<providers.md>).`,
			"Reference link: [Ref Providers][prov-ref]",
			"[prov-ref]: providers.md#homedepot",
			"```go",
			`import "github.com/eshaffer321/itemize/internal/adapters/providers"`,
			"// markdown-like text inside backtick fence: [x](not-a-file.md)",
			"```",
			"~~~markdown",
			"[y](also-not-a-file.md)",
			"~~~",
			"````markdown",
			"```",
			"[z](nested-fence-not-a-file.md)",
			"```",
			"````",
		}, "\n")

		findings := checkDocContent(root, "docs/guide.md", content)
		if len(findings) != 0 {
			t.Fatalf("expected no findings, got %v", findings)
		}
	})

	t.Run("flags missing paths, placeholder roots, legacy module, bad imports, and broken links", func(t *testing.T) {
		content := strings.Join([]string{
			"Old provider dir: `internal/providers/<name>/`",
			"Old file with lines: `internal/storage/storage.go:305-309`",
			"Old cmd: `go run cmd/sync/main.go`",
			"Legacy module: `github.com/eshaffer321/monarchmoney-sync-backend/internal/providers`",
			"Missing import: `github.com/eshaffer321/itemize/internal/processor`",
			"Missing brace entry: `internal/adapters/clients/{openai,missing}`",
			"Comma-separated paths: internal/missing_one,internal/missing_two",
			"Broken link: [Gone](design-migrations.md)",
			`Broken titled link: [Gone Titled](missing-titled.md "Guide")`,
			"Broken parent link: [Missing](../internal/nonexistent.go)",
			"Escaped backticks: \\`[Gone Escaped](missing-escaped.md)\\`",
			"Stray opener `",
			"# Interrupting Heading",
			"[Gone After Heading](missing-after-heading.md)",
			"stray closer `",
			"",
			"Escaping link to existing file outside checkout: [Escape](../../outside.md)",
			"Escaping repo path: `internal/../../outside.md`",
			"Broken ref link: [Gone Ref][gone-ref]",
			"[gone-ref]: missing-ref.md#section",
		}, "\n")

		findings := checkDocContent(root, "docs/guide.md", content)
		wantRefs := []string{
			"internal/providers",
			"internal/storage/storage.go",
			"cmd/sync/main.go",
			legacyModuleName,
			currentModulePrefix + "internal/processor",
			"internal/adapters/clients/missing",
			"internal/missing_one",
			"internal/missing_two",
			"design-migrations.md",
			"missing-titled.md",
			"../internal/nonexistent.go",
			"missing-escaped.md",
			"missing-after-heading.md",
			"../../outside.md",
			"internal/../../outside.md",
			"missing-ref.md",
		}

		if len(findings) != len(wantRefs) {
			t.Fatalf("expected %d findings, got %d: %v", len(wantRefs), len(findings), findings)
		}
		for i, want := range wantRefs {
			if findings[i].Ref != want {
				t.Errorf("finding[%d].Ref = %q, want %q (full: %s)", i, findings[i].Ref, want, findings[i])
			}
		}
	})

	t.Run("collectActiveDocs skips design docs, historical docs, and symlinks", func(t *testing.T) {
		mustWriteFile(t, filepath.Join(root, "AGENTS.md"), "# Agents\n")
		mustWriteFile(t, filepath.Join(root, "docs/design-future.md"), "# Design\n")
		mustWriteFile(t, filepath.Join(root, "docs/bug-fixes.md"), "# Bugs\n")
		mustWriteFile(t, filepath.Join(root, "docs/testing.md"), "# Testing\n")
		if err := os.Symlink("AGENTS.md", filepath.Join(root, "CLAUDE.md")); err != nil {
			t.Fatalf("create root symlink: %v", err)
		}
		if err := os.Symlink(filepath.Join(outer, "outside.md"), filepath.Join(root, "docs/linked.md")); err != nil {
			t.Fatalf("create docs symlink: %v", err)
		}

		got, err := collectActiveDocs(root)
		if err != nil {
			t.Fatalf("collectActiveDocs: %v", err)
		}
		want := []string{"AGENTS.md", "docs/providers.md", "docs/testing.md"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("collectActiveDocs = %v, want %v", got, want)
		}
	})
}

func collectActiveDocs(root string) ([]string, error) {
	var docs []string

	rootEntries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, entry := range rootEntries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		symlink, err := isSymlink(filepath.Join(root, entry.Name()))
		if err != nil {
			return nil, err
		}
		if symlink {
			continue
		}
		docs = append(docs, entry.Name())
	}

	docsDir := filepath.Join(root, "docs")
	docsDirSymlink, err := isSymlink(docsDir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil && !docsDirSymlink {
		docEntries, err := os.ReadDir(docsDir)
		if err != nil {
			return nil, err
		}
		for _, entry := range docEntries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
				continue
			}
			symlink, err := isSymlink(filepath.Join(docsDir, entry.Name()))
			if err != nil {
				return nil, err
			}
			if symlink {
				continue
			}
			name := entry.Name()
			if strings.HasPrefix(name, "design-") {
				continue
			}
			rel := "docs/" + name
			if historicalDocs[rel] {
				continue
			}
			docs = append(docs, rel)
		}
	}

	sort.Strings(docs)
	return docs, nil
}

func isSymlink(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	return info.Mode()&os.ModeSymlink != 0, nil
}

func checkDocContent(root, docPath, content string) []docPathFinding {
	var findings []docPathFinding
	lines := strings.Split(content, "\n")
	strippedLines := stripNonFencedInlineCodeSpans(lines)

	var fenceChar byte
	fenceLen := 0

	for idx, line := range lines {
		lineNum := idx + 1
		if nextChar, nextLen, isFence := updateFenceState(line, fenceChar, fenceLen); isFence {
			fenceChar, fenceLen = nextChar, nextLen
			continue
		}
		inFence := fenceLen > 0

		if strings.Contains(line, legacyModuleName) {
			findings = append(findings, docPathFinding{
				DocPath: docPath,
				Line:    lineNum,
				Ref:     legacyModuleName,
				Reason:  "obsolete Go module path",
			})
		}

		// Strip full web URLs so GitHub release/badge/issue links aren't misread as Go imports or repo paths.
		lineWithoutURLs := stripWebURLs(line)

		for _, m := range itemizeImportPattern.FindAllStringSubmatch(lineWithoutURLs, -1) {
			sub := cleanRefToken(m[2])
			if at := strings.IndexByte(sub, '@'); at >= 0 {
				sub = sub[:at]
			}
			for _, candidate := range expandPathCandidates(sub) {
				if !pathExists(root, candidate) {
					findings = append(findings, docPathFinding{
						DocPath: docPath,
						Line:    lineNum,
						Ref:     currentModulePrefix + candidate,
						Reason:  "Go import path does not exist",
					})
				}
			}
		}

		for _, m := range localPathPattern.FindAllStringSubmatch(lineWithoutURLs, -1) {
			raw := cleanRefToken(m[3])
			for _, candidate := range expandPathCandidates(raw) {
				if !pathExists(root, candidate) {
					findings = append(findings, docPathFinding{
						DocPath: docPath,
						Line:    lineNum,
						Ref:     candidate,
						Reason:  "repo path does not exist",
					})
				}
			}
		}

		if !inFence {
			docDir := filepath.Dir(filepath.FromSlash(docPath))
			lineWithoutCodeSpans := strippedLines[idx]
			for _, m := range markdownLinkPattern.FindAllStringSubmatch(lineWithoutCodeSpans, -1) {
				dest := m[1]
				if dest == "" {
					dest = m[2]
				}
				if finding, ok := checkRelativeMarkdownTarget(root, docDir, docPath, lineNum, dest); ok {
					findings = append(findings, finding)
				}
			}
			if m := markdownRefDefPattern.FindStringSubmatch(lineWithoutCodeSpans); m != nil {
				if finding, ok := checkRelativeMarkdownTarget(root, docDir, docPath, lineNum, m[1]); ok {
					findings = append(findings, finding)
				}
			}
		}
	}

	return findings
}

func checkRelativeMarkdownTarget(root, docDir, docPath string, lineNum int, rawTarget string) (docPathFinding, bool) {
	target := strings.TrimSpace(rawTarget)
	if len(target) >= 2 && target[0] == '<' && target[len(target)-1] == '>' {
		target = target[1 : len(target)-1]
	}
	if strings.HasPrefix(target, "http://") ||
		strings.HasPrefix(target, "https://") ||
		strings.HasPrefix(target, "mailto:") ||
		strings.HasPrefix(target, "#") {
		return docPathFinding{}, false
	}
	if hash := strings.IndexByte(target, '#'); hash >= 0 {
		target = target[:hash]
	}
	if target == "" {
		return docPathFinding{}, false
	}
	resolved := filepath.Clean(filepath.Join(root, docDir, filepath.FromSlash(target)))
	if !isWithinRoot(root, resolved) {
		return docPathFinding{
			DocPath: docPath,
			Line:    lineNum,
			Ref:     target,
			Reason:  "relative Markdown link escapes repository root",
		}, true
	}
	if _, err := os.Stat(resolved); err != nil {
		return docPathFinding{
			DocPath: docPath,
			Line:    lineNum,
			Ref:     target,
			Reason:  "relative Markdown link target does not exist",
		}, true
	}
	return docPathFinding{}, false
}

// stripNonFencedInlineCodeSpans blanks CommonMark inline code spans (including
// multiline spans within a paragraph) across non-fenced lines while preserving
// line boundaries and ignoring backslash-escaped opening backticks. This keeps
// literal link syntax inside inline code (e.g. `[label](target.md)`) out of
// Markdown-link scans while preserving links whose labels contain inline code
// (e.g. [`path`](../path)).
func stripNonFencedInlineCodeSpans(lines []string) []string {
	out := make([]string, len(lines))
	copy(out, lines)

	var fenceChar byte
	fenceLen := 0
	paraStart := -1

	flushParagraph := func(end int) {
		if paraStart < 0 || paraStart >= end {
			paraStart = -1
			return
		}
		joined := strings.Join(lines[paraStart:end], "\n")
		stripped := stripInlineCodeSpansPreservingNewlines(joined)
		parts := strings.Split(stripped, "\n")
		copy(out[paraStart:end], parts)
		paraStart = -1
	}

	for i, line := range lines {
		if nextChar, nextLen, isFence := updateFenceState(line, fenceChar, fenceLen); isFence {
			flushParagraph(i)
			fenceChar, fenceLen = nextChar, nextLen
			continue
		}
		if fenceLen > 0 || strings.TrimSpace(line) == "" {
			flushParagraph(i)
			continue
		}
		if startsMarkdownBlock(line) {
			flushParagraph(i)
			// Headings and other single-line blocks are stripped independently
			// so a stray backtick in a preceding paragraph cannot swallow them.
			out[i] = stripInlineCodeSpansPreservingNewlines(line)
			continue
		}
		if paraStart < 0 {
			paraStart = i
		}
	}
	flushParagraph(len(lines))
	return out
}

var atxHeadingPattern = regexp.MustCompile(`^\s{0,3}#{1,6}(?:[ \t]|$)`)

func startsMarkdownBlock(line string) bool {
	if atxHeadingPattern.MatchString(line) {
		return true
	}
	trimmed := strings.TrimLeft(line, " ")
	if strings.HasPrefix(trimmed, ">") {
		return true
	}
	return markdownRefDefPattern.MatchString(line)
}

func stripInlineCodeSpansPreservingNewlines(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		if text[i] != '`' {
			b.WriteByte(text[i])
			i++
			continue
		}
		if isEscapedByBackslash(text, i) {
			b.WriteByte('`')
			i++
			continue
		}
		runEnd := i
		for runEnd < len(text) && text[runEnd] == '`' {
			runEnd++
		}
		tickLen := runEnd - i

		// Find the matching closing backtick run of exact length tickLen.
		// Inside a code span, backslashes are literal in CommonMark.
		closeStart := -1
		for j := runEnd; j < len(text); {
			if text[j] != '`' {
				j++
				continue
			}
			k := j
			for k < len(text) && text[k] == '`' {
				k++
			}
			if k-j == tickLen {
				closeStart = j
				break
			}
			j = k
		}
		if closeStart < 0 {
			b.WriteString(text[i:runEnd])
			i = runEnd
			continue
		}
		spanEnd := closeStart + tickLen
		for k := i; k < spanEnd; k++ {
			if text[k] == '\n' {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
		i = spanEnd
	}
	return b.String()
}

func isEscapedByBackslash(s string, idx int) bool {
	backslashes := 0
	for i := idx - 1; i >= 0 && s[i] == '\\'; i-- {
		backslashes++
	}
	return backslashes%2 == 1
}

// updateFenceState tracks CommonMark fenced code blocks by marker character
// ('`' or '~') and opening run length so tilde fences and nested fences of
// different lengths are handled accurately.
func updateFenceState(line string, currentChar byte, currentLen int) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return currentChar, currentLen, false
	}
	ch := trimmed[0]
	runLen := 0
	for runLen < len(trimmed) && trimmed[runLen] == ch {
		runLen++
	}
	if runLen < 3 {
		return currentChar, currentLen, false
	}
	rest := strings.TrimSpace(trimmed[runLen:])

	if currentLen == 0 {
		// CommonMark forbids backticks in the info string of a backtick code fence.
		if ch == '`' && strings.ContainsRune(rest, '`') {
			return currentChar, currentLen, false
		}
		return ch, runLen, true
	}

	// A closing fence must use the same character, be at least as long as the
	// opening fence, and have only optional trailing whitespace.
	if ch == currentChar && runLen >= currentLen && rest == "" {
		return 0, 0, true
	}
	return currentChar, currentLen, false
}

func stripWebURLs(line string) string {
	return webURLPattern.ReplaceAllString(line, " ")
}

func cleanRefToken(raw string) string {
	s := strings.TrimRight(raw, ".,:;)]\"'`*")
	s = lineSuffixPattern.ReplaceAllString(s, "")
	s = strings.TrimSuffix(s, "/...")
	s = strings.TrimRight(s, "/")
	return s
}

// expandPathCandidates expands brace groups (e.g. a/{b,c}) and truncates any
// trailing placeholder segment (e.g. internal/adapters/providers/<name> ->
// internal/adapters/providers) so concrete prefix directories are still verified.
func expandPathCandidates(p string) []string {
	if p == "" {
		return nil
	}
	if m := braceGroupPattern.FindStringSubmatch(p); m != nil {
		prefix, items, suffix := m[1], m[2], m[3]
		var out []string
		for _, item := range strings.Split(items, ",") {
			item = strings.TrimSpace(item)
			if item == "" || item == "..." {
				continue
			}
			out = append(out, expandPathCandidates(prefix+item+suffix)...)
		}
		return out
	}

	parts := strings.Split(p, "/")
	var concrete []string
	for _, part := range parts {
		if part == "" || part == "..." || strings.ContainsAny(part, "<>[]*{}") {
			break
		}
		concrete = append(concrete, part)
	}
	if len(concrete) == 0 {
		return nil
	}
	return []string{strings.Join(concrete, "/")}
}

func pathExists(root, relSlashPath string) bool {
	if relSlashPath == "" {
		return true
	}
	resolved := filepath.Clean(filepath.Join(root, filepath.FromSlash(relSlashPath)))
	if !isWithinRoot(root, resolved) {
		return false
	}
	_, err := os.Stat(resolved)
	return err == nil
}

func isWithinRoot(root, candidate string) bool {
	cleanRoot := filepath.Clean(root)
	cleanCandidate := filepath.Clean(candidate)
	rel, err := filepath.Rel(cleanRoot, cleanCandidate)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func mustMkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
