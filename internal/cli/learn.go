package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	learnsvc "github.com/eshaffer321/itemize/internal/application/learn"
	appstatus "github.com/eshaffer321/itemize/internal/application/status"
	"github.com/eshaffer321/itemize/internal/domain/learn"
)

// LearnProposalJSON represents one learned item-to-category mapping in `itemize learn -json`.
type LearnProposalJSON struct {
	ItemName        string `json:"item_name"`
	CacheKey        string `json:"cache_key"`
	OldCategoryID   string `json:"old_category_id,omitempty"`
	OldCategoryName string `json:"old_category_name,omitempty"`
	NewCategoryID   string `json:"new_category_id"`
	NewCategoryName string `json:"new_category_name,omitempty"`
	OrderID         string `json:"order_id"`
	Provider        string `json:"provider"`
	ProcessedAt     string `json:"processed_at,omitempty"`
}

// LearnSkipJSON represents a skipped item/order during `itemize learn -json`.
type LearnSkipJSON struct {
	OrderID  string `json:"order_id"`
	Provider string `json:"provider,omitempty"`
	ItemName string `json:"item_name,omitempty"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

// LearnSummaryJSON summarizes scan, proposal, and apply counts for `itemize learn -json`.
type LearnSummaryJSON struct {
	RecordsScanned int            `json:"records_scanned"`
	Proposals      int            `json:"proposals"`
	Skipped        int            `json:"skipped"`
	Applied        int            `json:"applied"`
	Preserved      int            `json:"preserved"`
	SkipCounts     map[string]int `json:"skip_counts"`
}

// LearnJSONOutput is the structured payload for `itemize learn -json`.
type LearnJSONOutput struct {
	OK               bool                `json:"ok"`
	Command          string              `json:"command"`
	DryRun           bool                `json:"dry_run"`
	Days             int                 `json:"days"`
	Provider         string              `json:"provider,omitempty"`
	IncludeMultiItem bool                `json:"include_multi_item"`
	Timestamp        string              `json:"timestamp"`
	Summary          LearnSummaryJSON    `json:"summary"`
	Proposals        []LearnProposalJSON `json:"proposals"`
	Skips            []LearnSkipJSON     `json:"skips"`
	Error            *StructuredError    `json:"error,omitempty"`
}

// LearnService is the slice of the learn service the CLI needs.
type LearnService interface {
	Plan(ctx context.Context, opts learnsvc.Options) (*learnsvc.Plan, error)
	Apply(ctx context.Context, proposals []learn.Proposal) (learnsvc.ApplyResult, error)
}

// LearnDeps are the injectable dependencies of `itemize learn`.
type LearnDeps struct {
	Service LearnService
	Logger  *slog.Logger
	// IsTerminal reports whether in is interactive. Defaults to a char-device check.
	IsTerminal func(in io.Reader) bool
}

// learnStdinIsTerminal reports whether r is an interactive terminal (excluding /dev/null).
func learnStdinIsTerminal(r io.Reader) bool {
	return isReaderTerminal(r)
}

// HasVerboseFlag scans subcommand args for -verbose / --verbose before FlagSet parsing.
func HasVerboseFlag(args []string) bool { return scanBoolFlag(nil, args, "verbose", false) }

// LearnFlags holds parsed CLI flags for `itemize learn`.
type LearnFlags struct {
	Days             int
	DryRun           bool
	Provider         string
	Yes              bool
	IncludeMultiItem bool
	Verbose          bool
	JSON             bool
	jsonHint         bool
}

// ParseLearnFlags parses and validates CLI flags for `itemize learn`.
func ParseLearnFlags(args []string, errOut io.Writer) (LearnFlags, error) {
	var flags LearnFlags
	fs := flag.NewFlagSet("learn", flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)
	fs.IntVar(&flags.Days, "days", 30, "Look back this many days of processed orders")
	fs.BoolVar(&flags.DryRun, "dry-run", false, "Show what would be learned without saving")
	fs.StringVar(&flags.Provider, "provider", "", "Only consider one provider (walmart, costco, amazon, target, homedepot)")
	fs.BoolVar(&flags.Yes, "yes", false, "Apply without the confirmation prompt")
	fs.BoolVar(&flags.IncludeMultiItem, "include-multi-item", false, "Also learn from whole-order recategorizations of multi-item orders")
	fs.BoolVar(&flags.Verbose, "verbose", false, "Verbose debug logging")
	fs.Var(preservingBoolFlag{value: &flags.JSON}, "json", "Emit structured JSON output on stdout")
	err := fs.Parse(args)
	flags.jsonHint = resolveFlagJSON(fs, args, flags.JSON, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return LearnFlags{}, err
		}
		return flags, asUsageError(fmt.Errorf("learn: %w", err))
	}
	if fs.NArg() > 0 {
		return flags, asUsageError(fmt.Errorf("learn: unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	if flags.Days <= 0 {
		return flags, asUsageError(fmt.Errorf("learn: -days must be positive"))
	}
	flags.Provider = strings.TrimSpace(flags.Provider)
	return flags, nil
}

// RunLearnCommand executes `itemize learn`: it finds categories corrected in
// Monarch since itemize wrote them and saves them to the categorizer cache.
func RunLearnCommand(ctx context.Context, deps LearnDeps, args []string, in io.Reader, out io.Writer) error {
	flags, err := ParseLearnFlags(args, nil)
	if err != nil {
		return err
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	isTerm := deps.IsTerminal
	if isTerm == nil {
		isTerm = learnStdinIsTerminal
	}

	// Fail fast, before any network call, if we could not confirm.
	if flags.JSON && !flags.DryRun && !flags.Yes {
		return asUsageError(errors.New("learn: -json cannot prompt interactively; pass -yes to apply or -dry-run to preview"))
	}
	if !flags.DryRun && !flags.Yes && !isTerm(in) {
		return errors.New("learn: stdin is not a terminal; pass -yes to apply without confirmation or -dry-run to preview")
	}

	logger.Info("Scanning for manual category corrections", "days", flags.Days, "provider", flags.Provider)
	plan, err := deps.Service.Plan(ctx, learnsvc.Options{Days: flags.Days, Provider: flags.Provider, IncludeMultiItem: flags.IncludeMultiItem})
	if err != nil {
		return fmt.Errorf("learn: %w", err)
	}

	if flags.JSON {
		var applyRes learnsvc.ApplyResult
		if len(plan.Proposals) > 0 && !flags.DryRun {
			applyRes, err = deps.Service.Apply(ctx, plan.Proposals)
			if err != nil {
				return &learnPartialError{
					plan:     plan,
					applyRes: applyRes,
					err:      fmt.Errorf("learn: %w", err),
				}
			}
		}
		return writeJSON(out, buildLearnJSONOutput(flags, plan, applyRes, time.Now()))
	}

	_, _ = fmt.Fprintf(out, "Scanned %d processed order(s).\n", plan.RecordsScanned)
	printLearnProposals(out, plan.Proposals)
	printLearnSkips(out, plan.Skips)

	if len(plan.Proposals) == 0 {
		return nil
	}
	if flags.DryRun {
		_, _ = fmt.Fprintf(out, "\nDry run: %d categorization(s) would be learned; nothing saved.\n", len(plan.Proposals))
		return nil
	}

	if !flags.Yes {
		ok, err := confirmLearn(in, out, len(plan.Proposals))
		if err != nil {
			return err
		}
		if !ok {
			_, _ = fmt.Fprintln(out, "Aborted; nothing saved.")
			return nil
		}
	}

	res, err := deps.Service.Apply(ctx, plan.Proposals)
	if err != nil {
		return fmt.Errorf("learn: %w", err)
	}
	_, _ = fmt.Fprintf(out, "Learned %d categorization(s).", res.Written)
	if res.Preserved > 0 {
		_, _ = fmt.Fprintf(out, " %d kept because a manual override exists.", res.Preserved)
	}
	_, _ = fmt.Fprintln(out)
	return nil
}

func buildLearnJSONOutput(flags LearnFlags, plan *learnsvc.Plan, applyRes learnsvc.ApplyResult, now time.Time) LearnJSONOutput {
	proposals := make([]LearnProposalJSON, 0)
	skips := make([]LearnSkipJSON, 0)
	skipCounts := make(map[string]int)
	recordsScanned := 0

	if plan != nil {
		recordsScanned = plan.RecordsScanned
		proposals = make([]LearnProposalJSON, 0, len(plan.Proposals))
		for _, p := range plan.Proposals {
			proposals = append(proposals, LearnProposalJSON{
				ItemName:        p.ItemName,
				CacheKey:        p.CacheKey,
				OldCategoryID:   p.OldCategoryID,
				OldCategoryName: p.OldCategoryName,
				NewCategoryID:   p.NewCategoryID,
				NewCategoryName: p.NewCategoryName,
				OrderID:         p.OrderID,
				Provider:        p.Provider,
				ProcessedAt:     appstatus.FormatRFC3339UTC(p.ProcessedAt),
			})
		}
		skips = make([]LearnSkipJSON, 0, len(plan.Skips))
		for _, s := range plan.Skips {
			reason := string(s.Reason)
			skipCounts[reason]++
			skips = append(skips, LearnSkipJSON{
				OrderID:  s.OrderID,
				Provider: s.Provider,
				ItemName: s.ItemName,
				Reason:   reason,
				Detail:   s.Detail,
			})
		}
	}

	return LearnJSONOutput{
		OK:               true,
		Command:          "learn",
		DryRun:           flags.DryRun,
		Days:             flags.Days,
		Provider:         flags.Provider,
		IncludeMultiItem: flags.IncludeMultiItem,
		Timestamp:        now.UTC().Format(time.RFC3339),
		Summary: LearnSummaryJSON{
			RecordsScanned: recordsScanned,
			Proposals:      len(proposals),
			Skipped:        len(skips),
			Applied:        applyRes.Written,
			Preserved:      applyRes.Preserved,
			SkipCounts:     skipCounts,
		},
		Proposals: proposals,
		Skips:     skips,
	}
}

type learnPartialError struct {
	plan     *learnsvc.Plan
	applyRes learnsvc.ApplyResult
	err      error
}

func (e *learnPartialError) Error() string { return e.err.Error() }
func (e *learnPartialError) Unwrap() error { return e.err }

func buildLearnErrorJSONOutput(flags LearnFlags, err error, now time.Time) LearnJSONOutput {
	var pe *learnPartialError
	if errors.As(err, &pe) {
		out := buildLearnJSONOutput(flags, pe.plan, pe.applyRes, now)
		out.OK = false
		out.Error = classifyCLIError(pe.err, "", "", "", "learn")
		return out
	}
	return LearnJSONOutput{
		OK:               false,
		Command:          "learn",
		DryRun:           flags.DryRun,
		Days:             flags.Days,
		Provider:         flags.Provider,
		IncludeMultiItem: flags.IncludeMultiItem,
		Timestamp:        now.UTC().Format(time.RFC3339),
		Summary: LearnSummaryJSON{
			SkipCounts: map[string]int{},
		},
		Proposals: []LearnProposalJSON{},
		Skips:     []LearnSkipJSON{},
		Error:     classifyCLIError(err, "", "", "", "learn"),
	}
}

func confirmLearn(in io.Reader, out io.Writer, n int) (bool, error) {
	_, _ = fmt.Fprintf(out, "\nSave %d learned categorization(s)? [y/N]: ", n)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("learn: read confirmation: %w", err)
	}
	if errors.Is(err, io.EOF) && line == "" {
		return false, nil // EOF is never consent
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

func printLearnProposals(out io.Writer, props []learn.Proposal) {
	if len(props) == 0 {
		_, _ = fmt.Fprintln(out, "No manual category corrections to learn.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ITEM\tPROVIDER\tOLD CATEGORY → NEW CATEGORY\tORDER")
	for _, p := range props {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s → %s\t%s\n", p.ItemName, p.Provider,
			displayOr(p.OldCategoryName, p.OldCategoryID), displayOr(p.NewCategoryName, p.NewCategoryID), p.OrderID)
	}
	_ = tw.Flush()
}

func printLearnSkips(out io.Writer, skips []learn.Skip) {
	if len(skips) == 0 {
		return
	}
	counts := map[learn.SkipReason]int{}
	for _, s := range skips {
		counts[s.Reason]++
	}
	reasons := make([]string, 0, len(counts))
	for r := range counts {
		reasons = append(reasons, string(r))
	}
	sort.Strings(reasons)
	_, _ = fmt.Fprintln(out, "\nSkipped:")
	for _, r := range reasons {
		_, _ = fmt.Fprintf(out, "  %-28s %d\n", r, counts[learn.SkipReason(r)])
	}
}

func displayOr(name, fallback string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return fallback
}
