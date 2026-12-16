package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/owners"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// OwnersDeps supplies dependencies for `itemize owners` so CLI flows are testable
// without live Monarch calls or terminal TTYs.
type OwnersDeps struct {
	OwnersPath   string
	Config       *config.Config
	GetHousehold func(ctx context.Context, cfg *config.Config) (*monarch.Household, error)
	Discover     func(cfg *config.Config) (targets.Discovery, error)
	IsTerminal   func(r io.Reader) bool
}

// RunOwnersWithConfig wires the real Monarch client and target discovery into `itemize owners`.
// It requires MONARCH_COOKIE (or config.yaml monarch.cookie) and does not require an LLM key.
func RunOwnersWithConfig(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	args []string,
	in io.Reader,
	out io.Writer,
) error {
	ownersPath, err := config.DefaultOwnersPath()
	if err != nil {
		return fmt.Errorf("owners: %w", err)
	}
	deps := OwnersDeps{
		OwnersPath: ownersPath,
		Config:     cfg,
		GetHousehold: func(hctx context.Context, c *config.Config) (*monarch.Household, error) {
			mClient, err := clients.NewMonarchClient(c, logger)
			if err != nil {
				return nil, err
			}
			return mClient.Household.Get(hctx)
		},
		Discover: DiscoverTargets,
	}
	return RunOwnersCommand(ctx, deps, args, in, out)
}

// RunOwnersCommand executes `itemize owners [list|set|clear]`.
func RunOwnersCommand(
	ctx context.Context,
	deps OwnersDeps,
	args []string,
	in io.Reader,
	out io.Writer,
) error {
	if out == nil {
		out = io.Discard
	}
	if deps.OwnersPath == "" {
		ownersPath, err := config.DefaultOwnersPath()
		if err != nil {
			return fmt.Errorf("owners: %w", err)
		}
		deps.OwnersPath = ownersPath
	}

	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	} else if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		printOwnersUsage(out)
		return nil
	}

	switch sub {
	case "help":
		printOwnersUsage(out)
		return nil
	case "list":
		return runOwnersList(ctx, deps, rest, out)
	case "set":
		return runOwnersSet(ctx, deps, rest, in, out)
	case "clear", "unset":
		return runOwnersClear(deps, rest, out)
	default:
		return asUsageError(fmt.Errorf("owners: unknown subcommand %q (expected list, set, or clear)", sub))
	}
}

func runOwnersList(ctx context.Context, deps OwnersDeps, args []string, out io.Writer) error {
	ownersPath, posArgs, helpRequested, err := parseOwnersFlags("owners list", deps.OwnersPath, args)
	if err != nil {
		return err
	}
	if helpRequested {
		printOwnersUsage(out)
		return nil
	}
	if len(posArgs) > 0 {
		return asUsageError(fmt.Errorf("owners list: unexpected arguments: %s", strings.Join(posArgs, " ")))
	}

	cfg, svc, err := resolveOwnersService(deps, ownersPath)
	if err != nil {
		return err
	}
	if deps.GetHousehold == nil {
		return fmt.Errorf("owners: Monarch household fetcher not configured")
	}
	hh, err := deps.GetHousehold(ctx, cfg)
	if err != nil {
		return fmt.Errorf("owners: failed to fetch Monarch household: %w", err)
	}

	rows, err := svc.List(hh)
	if err != nil {
		return fmt.Errorf("owners: %w", err)
	}

	hhName := strings.TrimSpace(hh.Name)
	if hhName == "" {
		hhName = "(unnamed)"
	}
	_, _ = fmt.Fprintf(out, "Monarch Household: %s\n", hhName)
	_, _ = fmt.Fprintln(out, "Available owners:")
	for i, u := range hh.Users {
		_, _ = fmt.Fprintf(out, "  [%d] %s\n", i+1, owners.UserLabel(u))
	}
	_, _ = fmt.Fprintf(out, "  [%d] %s\n\n", len(hh.Users)+1, owners.SharedOwnerValue)

	_, _ = fmt.Fprintln(out, "Provider Account Owners:")
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "  (no configured provider accounts found)")
	} else {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  TARGET\tKEY\tOWNER\tSTATUS")
		for _, row := range rows {
			ownerDisplay := "-"
			status := row.Status
			switch row.Status {
			case owners.StatusOK:
				ownerDisplay = row.ResolvedLabel
			case owners.StatusInvalid:
				ownerDisplay = row.ConfiguredOwner
				status = fmt.Sprintf("invalid (%s)", row.Error)
			}
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", row.DisplayName, row.Target, ownerDisplay, status)
		}
		_ = tw.Flush()
	}

	_, _ = fmt.Fprintln(out, "\nRun 'itemize owners set' to assign owners interactively.")
	return nil
}

func runOwnersSet(ctx context.Context, deps OwnersDeps, args []string, in io.Reader, out io.Writer) error {
	ownersPath, posArgs, helpRequested, err := parseOwnersFlags("owners set", deps.OwnersPath, args)
	if err != nil {
		return err
	}
	if helpRequested {
		printOwnersUsage(out)
		return nil
	}
	if len(posArgs) > 2 {
		return asUsageError(fmt.Errorf("owners set: expected [target] [owner], got %d arguments", len(posArgs)))
	}

	cfg, svc, err := resolveOwnersService(deps, ownersPath)
	if err != nil {
		return err
	}

	// Non-interactive direct form: `itemize owners set <target> <owner>`
	if len(posArgs) == 2 {
		if _, err := owners.ParseTarget(posArgs[0]); err != nil {
			return asUsageError(fmt.Errorf("owners set: %w", err))
		}
		ownerInput := strings.TrimSpace(posArgs[1])
		if ownerInput == "" {
			return asUsageError(fmt.Errorf("owners set: %w", owners.ErrEmptyOwner))
		}
		var hh *monarch.Household
		if !strings.EqualFold(ownerInput, owners.SharedOwnerValue) {
			if deps.GetHousehold == nil {
				return fmt.Errorf("owners: Monarch household fetcher not configured")
			}
			hh, err = deps.GetHousehold(ctx, cfg)
			if err != nil {
				return fmt.Errorf("owners: failed to fetch Monarch household: %w", err)
			}
		}
		res, err := svc.Set(posArgs[0], ownerInput, hh)
		if err != nil {
			if errors.Is(err, owners.ErrInvalidTarget) || errors.Is(err, owners.ErrEmptyOwner) {
				return asUsageError(fmt.Errorf("owners set: %w", err))
			}
			return fmt.Errorf("owners set: %w", err)
		}
		_, _ = fmt.Fprintf(out, "Saved %s -> %s in %s\n", res.Target, res.ResolvedLabel, ownersPath)
		return nil
	}

	if deps.GetHousehold == nil {
		return fmt.Errorf("owners: Monarch household fetcher not configured")
	}

	// Interactive wizard form: `itemize owners set` or `itemize owners set <target>`
	isTerm := deps.IsTerminal
	if isTerm == nil {
		isTerm = isReaderTerminal
	}
	if !isTerm(in) {
		return errors.New("owners set: stdin is not a terminal; pass 'itemize owners set <target> <owner>' to set non-interactively")
	}

	var rows []owners.TargetMapping
	if len(posArgs) == 1 {
		row, err := svc.LookupTarget(posArgs[0])
		if err != nil {
			if errors.Is(err, owners.ErrInvalidTarget) {
				return asUsageError(fmt.Errorf("owners set: %w", err))
			}
			return fmt.Errorf("owners set: %w", err)
		}
		rows = []owners.TargetMapping{row}
	} else {
		rows, err = svc.Targets()
		if err != nil {
			return fmt.Errorf("owners: %w", err)
		}
		if len(rows) == 0 {
			return errors.New("owners set: no configured provider accounts found; pass a target like 'itemize owners set amazon:wife'")
		}
	}

	hh, err := deps.GetHousehold(ctx, cfg)
	if err != nil {
		return fmt.Errorf("owners: failed to fetch Monarch household: %w", err)
	}

	choices := buildOwnerMenuChoices(hh)
	hhName := strings.TrimSpace(hh.Name)
	if hhName == "" {
		hhName = "(unnamed)"
	}
	_, _ = fmt.Fprintf(out, "Monarch Household: %s\n", hhName)
	for i, ch := range choices {
		_, _ = fmt.Fprintf(out, "  [%d] %s\n", i+1, ch.Label)
	}
	_, _ = fmt.Fprintln(out, "  [0] Unset (leave Monarch default)")
	_, _ = fmt.Fprintln(out, "  [Enter] Keep current · [q] Quit without saving")

	reader := bufio.NewReader(in)
	var updates []config.OwnerUpdate
	type savedSummary struct {
		Key   string
		Label string
	}
	var summaries []savedSummary

	for _, row := range rows {
		current := "unset"
		if row.ConfiguredOwner != "" {
			if resolved, rErr := owners.Resolve(row.ConfiguredOwner, hh); rErr == nil {
				current = resolved.Label
			} else {
				current = fmt.Sprintf("%s (invalid)", row.ConfiguredOwner)
			}
		}
		_, _ = fmt.Fprintf(out, "\n%s (%s) [current: %s]\n", row.DisplayName, row.Target, current)

		for {
			_, _ = fmt.Fprintf(out, "Select [1-%d, 0=unset, Enter=keep, q=quit]: ", len(choices))
			line, readErr := reader.ReadString('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return fmt.Errorf("owners set: read input: %w", readErr)
			}
			input := strings.TrimSpace(line)
			if errors.Is(readErr, io.EOF) && input == "" {
				_, _ = fmt.Fprintln(out, "\nAborted; nothing saved.")
				return nil
			}
			if strings.EqualFold(input, "q") || strings.EqualFold(input, "quit") {
				_, _ = fmt.Fprintln(out, "Aborted; nothing saved.")
				return nil
			}
			if input == "" {
				break
			}
			idx, convErr := strconv.Atoi(input)
			if convErr != nil || idx < 0 || idx > len(choices) {
				_, _ = fmt.Fprintf(out, "Invalid choice %q; enter 0-%d, Enter, or q.\n", input, len(choices))
				if errors.Is(readErr, io.EOF) {
					_, _ = fmt.Fprintln(out, "Aborted; nothing saved.")
					return nil
				}
				continue
			}
			if idx == 0 {
				updates = append(updates, config.OwnerUpdate{
					Provider: row.Provider,
					Account:  row.Account,
					Owner:    "",
				})
				summaries = append(summaries, savedSummary{Key: row.Target, Label: "unset"})
			} else {
				chosen := choices[idx-1]
				updates = append(updates, config.OwnerUpdate{
					Provider: row.Provider,
					Account:  row.Account,
					Owner:    chosen.ConfigValue,
				})
				summaries = append(summaries, savedSummary{Key: row.Target, Label: chosen.Label})
			}
			break
		}
	}

	if len(updates) == 0 {
		_, _ = fmt.Fprintln(out, "\nNo changes made.")
		return nil
	}

	if err := svc.ApplyUpdates(updates); err != nil {
		return fmt.Errorf("owners set: %w", err)
	}

	_, _ = fmt.Fprintf(out, "\nSaved to %s:\n", ownersPath)
	for _, s := range summaries {
		_, _ = fmt.Fprintf(out, "  %s -> %s\n", s.Key, s.Label)
	}
	return nil
}

func runOwnersClear(deps OwnersDeps, args []string, out io.Writer) error {
	ownersPath, posArgs, helpRequested, err := parseOwnersFlags("owners clear", deps.OwnersPath, args)
	if err != nil {
		return err
	}
	if helpRequested {
		printOwnersUsage(out)
		return nil
	}
	if len(posArgs) != 1 {
		return asUsageError(fmt.Errorf("owners clear: expected 1 argument <target> (e.g. amazon:wife)"))
	}

	_, svc, err := resolveOwnersService(deps, ownersPath)
	if err != nil {
		return err
	}
	res, err := svc.Clear(posArgs[0])
	if err != nil {
		if errors.Is(err, owners.ErrInvalidTarget) {
			return asUsageError(fmt.Errorf("owners clear: %w", err))
		}
		return fmt.Errorf("owners clear: %w", err)
	}
	_, _ = fmt.Fprintf(out, "Cleared owner for %s in %s\n", res.Target, ownersPath)
	return nil
}

func parseOwnersFlags(name, defaultPath string, args []string) (string, []string, bool, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	filePath := fs.String("file", defaultPath, "Path to owners YAML file (defaults to ~/.itemize/owners.yaml)")
	_ = fs.Bool("verbose", false, "Verbose debug logging")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", nil, true, nil
		}
		return "", nil, false, asUsageError(fmt.Errorf("%s: %w", name, err))
	}
	return *filePath, fs.Args(), false, nil
}

func resolveOwnersService(deps OwnersDeps, ownersPath string) (*config.Config, *owners.Service, error) {
	if deps.Config != nil && ownersPath == deps.OwnersPath {
		svc, err := owners.NewService(deps.Config, ownersPath, deps.Discover)
		if err != nil {
			return nil, nil, fmt.Errorf("owners: %w", err)
		}
		return deps.Config, svc, nil
	}
	defaultPath, _ := config.DefaultOwnersPath()
	if defaultPath != "" && ownersPath == defaultPath {
		cfg := config.LoadOrEnv()
		if cfg.LoadWarning != "" {
			return nil, nil, fmt.Errorf("owners: %s", cfg.LoadWarning)
		}
		svc, err := owners.NewService(cfg, ownersPath, deps.Discover)
		if err != nil {
			return nil, nil, fmt.Errorf("owners: %w", err)
		}
		return cfg, svc, nil
	}
	svc, err := owners.NewService(nil, ownersPath, deps.Discover)
	if err != nil {
		return nil, nil, fmt.Errorf("owners: %w", err)
	}
	hhCfg := deps.Config
	if hhCfg == nil {
		hhCfg = &config.Config{}
	}
	return hhCfg, svc, nil
}

type ownerMenuChoice struct {
	Label       string
	ConfigValue string
}

func buildOwnerMenuChoices(hh *monarch.Household) []ownerMenuChoice {
	var choices []ownerMenuChoice
	if hh != nil {
		for _, u := range hh.Users {
			if u == nil || strings.TrimSpace(u.ID) == "" {
				continue
			}
			choices = append(choices, ownerMenuChoice{
				Label:       owners.UserLabel(u),
				ConfigValue: owners.ConfigValueForUser(u, hh.Users),
			})
		}
	}
	choices = append(choices, ownerMenuChoice{
		Label:       owners.SharedOwnerValue,
		ConfigValue: owners.SharedOwnerValue,
	})
	return choices
}

func printOwnersUsage(out io.Writer) {
	_, _ = fmt.Fprint(out, `Usage:
  itemize owners [list] [-file path]
  itemize owners set [-file path]
  itemize owners set [-file path] <target> [owner]
  itemize owners clear [-file path] <target>

Manage Monarch transaction owner associations for provider accounts.
Mappings are saved to ~/.itemize/owners.yaml by default (or -file / ITEMIZE_OWNERS_FILE).

Targets:
  costco, walmart, homedepot, amazon:<account>, target:<account>
  (or amazon / target to set a provider-level fallback owner)

Examples:
  itemize owners
  itemize owners set
  itemize owners set amazon:wife "Jane"
  itemize owners set costco Shared
  itemize owners clear amazon:wife
`)
}
