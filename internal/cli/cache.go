package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// RunCacheCommand executes `itemize cache <list|delete|clear>` against repo.
func RunCacheCommand(repo storage.CategoryCacheRepository, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("cache requires a subcommand: list, delete, or clear")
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
	default:
		return fmt.Errorf("unknown cache subcommand %q (expected: list, delete, or clear)", subcmd)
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
