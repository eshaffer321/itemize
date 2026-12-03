package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"gopkg.in/yaml.v3"
)

// RunCacheCommand executes `itemize cache <list|delete|clear|suggest-rules>` against repo.
func RunCacheCommand(repo storage.CategoryCacheRepository, args []string, out io.Writer) error {
	return RunCacheCommandWithRules(repo, nil, args, out)
}

// RunCacheCommandWithRules executes `itemize cache` subcommands while accounting
// for existing deterministic config rules when suggesting new rules.
func RunCacheCommandWithRules(repo storage.CategoryCacheRepository, existingRules []config.CategorizationRule, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("cache requires a subcommand: list, delete, clear, or suggest-rules")
	}

	subcmd := args[0]
	subArgs := args[1:]

	switch subcmd {
	case "list":
		return runCacheList(repo, subArgs, out)
	case "delete":
		return runCacheDelete(repo, subArgs, out)
	case "clear":
		return runCacheClear(repo, subArgs, out)
	case "suggest-rules":
		return runCacheSuggestRules(repo, existingRules, subArgs, out)
	default:
		return fmt.Errorf("unknown cache subcommand %q (expected: list, delete, clear, or suggest-rules)", subcmd)
	}
}

func runCacheList(repo storage.CategoryCacheRepository, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("cache list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	limit := fs.Int("limit", 200, "Maximum number of cached entries to display")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("cache list: %w", err)
	}

	filter := strings.TrimSpace(strings.Join(fs.Args(), " "))
	entries, err := repo.ListCachedCategories(filter, *limit)
	if err != nil {
		return fmt.Errorf("list cached categories: %w", err)
	}

	if len(entries) == 0 {
		if filter != "" {
			_, _ = fmt.Fprintf(out, "No cached categorizations matching %q.\n", filter)
		} else {
			_, _ = fmt.Fprintln(out, "No cached categorizations found.")
		}
		return nil
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ITEM\tCATEGORY\tSOURCE\tHITS\tMODEL\tLAST USED")
	for _, e := range entries {
		catDisplay := e.CategoryName
		if catDisplay == "" {
			catDisplay = e.CategoryID
		}
		source := e.Source
		if source == "" {
			source = storage.CacheSourceLLM
		}
		lastUsed := ""
		if !e.LastUsedAt.IsZero() {
			lastUsed = e.LastUsedAt.Local().Format("2006-01-02")
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n",
			e.ItemName,
			catDisplay,
			source,
			e.HitCount,
			e.Model,
			lastUsed,
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "\nShowing %d cached item(s).\n", len(entries))
	return nil
}

func runCacheDelete(repo storage.CategoryCacheRepository, args []string, out io.Writer) error {
	pattern := strings.TrimSpace(strings.Join(args, " "))
	if pattern == "" {
		return fmt.Errorf("cache delete requires a search pattern (e.g. 'itemize cache delete \"dog food\"')")
	}

	removed, err := repo.DeleteCachedCategories(pattern)
	if err != nil {
		return fmt.Errorf("delete cached categories: %w", err)
	}
	_, _ = fmt.Fprintf(out, "Deleted %d cached item(s) matching %q.\n", removed, pattern)
	return nil
}

func runCacheClear(repo storage.CategoryCacheRepository, args []string, out io.Writer) error {
	if len(args) > 0 {
		return fmt.Errorf("cache clear does not accept arguments")
	}
	removed, err := repo.ClearCategoryCache()
	if err != nil {
		return fmt.Errorf("clear category cache: %w", err)
	}
	_, _ = fmt.Fprintf(out, "Cleared %d cached item(s).\n", removed)
	return nil
}

const maxSuggestConflictLoad = 2000

func runCacheSuggestRules(repo storage.CategoryCacheRepository, existingRules []config.CategorizationRule, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("cache suggest-rules", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	minHits := fs.Int("min-hits", categorizer.DefaultSuggestMinHits, "Minimum hit count for single-item exact rule suggestions")
	limit := fs.Int("limit", categorizer.DefaultSuggestLimit, "Maximum number of suggested rules to output")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("cache suggest-rules: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("cache suggest-rules does not accept positional arguments")
	}
	if *minHits < 1 {
		return fmt.Errorf("cache suggest-rules: -min-hits must be >= 1")
	}
	if *limit < 1 {
		return fmt.Errorf("cache suggest-rules: -limit must be >= 1")
	}

	compiled, err := clients.CompileCategorizerRules(existingRules)
	if err != nil {
		return fmt.Errorf("compile existing categorizer rules: %w", err)
	}

	confirmedEntries, err := repo.ListCachedCategoriesBySources([]string{storage.CacheSourceUser, storage.CacheSourceLearned}, 0)
	if err != nil {
		return fmt.Errorf("list confirmed cached categories: %w", err)
	}
	allEntries, err := repo.ListCachedCategories("", maxSuggestConflictLoad)
	if err != nil {
		return fmt.Errorf("list cached categories: %w", err)
	}

	suggestions := categorizer.SuggestRules(
		toCacheEntrySnapshots(confirmedEntries),
		toCacheEntrySnapshots(allEntries),
		categorizer.SuggestRulesOptions{
			MinHits:       *minHits,
			Limit:         *limit,
			ExistingRules: compiled,
		},
	)
	if len(suggestions) == 0 {
		_, _ = fmt.Fprintln(out, "No new rule suggestions found from user or learned cache entries.")
		return nil
	}

	_, _ = fmt.Fprintln(out, "# Suggested rules from user/learned cache entries (copy into config.yaml):")
	_, _ = fmt.Fprintln(out, "categorizer:")
	_, _ = fmt.Fprintln(out, "  rules:")
	for _, s := range suggestions {
		sources := strings.Join(s.Sources, ", ")
		if s.Contains != "" {
			_, _ = fmt.Fprintf(out, "    # %d item(s), %d hit(s) [%s] (e.g., %s)\n", s.MatchCount, s.TotalHits, sources, formatSuggestCommentExamples(s.Examples))
			containsScalar, err := marshalDoubleQuotedYAML(s.Contains)
			if err != nil {
				return fmt.Errorf("format suggested contains rule: %w", err)
			}
			_, _ = fmt.Fprintf(out, "    - contains: %s\n", containsScalar)
		} else {
			_, _ = fmt.Fprintf(out, "    # %d hit(s) [%s]\n", s.TotalHits, sources)
			exactScalar, err := marshalDoubleQuotedYAML(s.Exact)
			if err != nil {
				return fmt.Errorf("format suggested exact rule: %w", err)
			}
			_, _ = fmt.Fprintf(out, "    - exact: %s\n", exactScalar)
		}
		catScalar, err := marshalDoubleQuotedYAML(s.Category)
		if err != nil {
			return fmt.Errorf("format suggested rule category: %w", err)
		}
		_, _ = fmt.Fprintf(out, "      category: %s\n", catScalar)
	}
	return nil
}

func toCacheEntrySnapshots(entries []storage.CategoryCacheEntry) []categorizer.CacheEntrySnapshot {
	out := make([]categorizer.CacheEntrySnapshot, len(entries))
	for i, e := range entries {
		out[i] = categorizer.CacheEntrySnapshot{
			ItemName:     e.ItemName,
			CategoryID:   e.CategoryID,
			CategoryName: e.CategoryName,
			Source:       e.Source,
			HitCount:     e.HitCount,
		}
	}
	return out
}

func marshalDoubleQuotedYAML(val string) (string, error) {
	node := yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!str",
		Style: yaml.DoubleQuotedStyle,
		Value: val,
	}
	raw, err := yaml.Marshal(&node)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(raw), "\r\n"), nil
}

func formatSuggestCommentExamples(examples []string) string {
	const maxShown = 3
	shown := make([]string, 0, maxShown)
	for i, ex := range examples {
		if i >= maxShown {
			break
		}
		clean := strings.Join(strings.Fields(ex), " ")
		if clean != "" {
			shown = append(shown, clean)
		}
	}
	summary := strings.Join(shown, ", ")
	if len(examples) > maxShown {
		summary += fmt.Sprintf(", +%d more", len(examples)-maxShown)
	}
	return summary
}
