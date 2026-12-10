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

	cfg, err := resolveOwnersConfig(deps, ownersPath)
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

	rows, err := collectOwnerTargets(cfg, deps.Discover)
	if err != nil {
		return err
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
			status := "unset"
			if row.ConfiguredOwner != "" {
				resolved, rErr := owners.Resolve(row.ConfiguredOwner, hh)
				if rErr != nil {
					ownerDisplay = row.ConfiguredOwner
					status = fmt.Sprintf("invalid (%v)", rErr)
				} else {
					ownerDisplay = resolved.Label
					status = "ok"
				}
			}
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", row.DisplayName, row.Key, ownerDisplay, status)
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

	cfg, err := resolveOwnersConfig(deps, ownersPath)
	if err != nil {
		return err
	}
	if deps.GetHousehold == nil {
		return fmt.Errorf("owners: Monarch household fetcher not configured")
	}

	// Non-interactive direct form: `itemize owners set <target> <owner>`
	if len(posArgs) == 2 {
		targetRow, err := parseOwnerTargetSpec(cfg, posArgs[0])
		if err != nil {
			return fmt.Errorf("owners set: %w", err)
		}
		hh, err := deps.GetHousehold(ctx, cfg)
		if err != nil {
			return fmt.Errorf("owners: failed to fetch Monarch household: %w", err)
		}
		resolved, err := owners.Resolve(posArgs[1], hh)
		if err != nil {
			return fmt.Errorf("owners set: %w", err)
		}
		canonicalVal := canonicalConfigValue(resolved, hh)
		if err := config.UpdateOwnersInFile(ownersPath, []config.OwnerUpdate{{
			Provider: targetRow.Provider,
			Account:  targetRow.ConfigAccount,
			Owner:    canonicalVal,
		}}); err != nil {
			return fmt.Errorf("owners set: %w", err)
		}
		_, _ = fmt.Fprintf(out, "Saved %s -> %s in %s\n", targetRow.Key, resolved.Label, ownersPath)
		return nil
	}

	// Interactive wizard form: `itemize owners set` or `itemize owners set <target>`
	isTerm := deps.IsTerminal
	if isTerm == nil {
		isTerm = isReaderTerminal
	}
	if !isTerm(in) {
		return errors.New("owners set: stdin is not a terminal; pass 'itemize owners set <target> <owner>' to set non-interactively")
	}

	var rows []ownerTargetRow
	if len(posArgs) == 1 {
		row, err := parseOwnerTargetSpec(cfg, posArgs[0])
		if err != nil {
			return fmt.Errorf("owners set: %w", err)
		}
		rows = []ownerTargetRow{row}
	} else {
		rows, err = collectOwnerTargets(cfg, deps.Discover)
		if err != nil {
			return err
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
		_, _ = fmt.Fprintf(out, "\n%s (%s) [current: %s]\n", row.DisplayName, row.Key, current)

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
					Account:  row.ConfigAccount,
					Owner:    "",
				})
				summaries = append(summaries, savedSummary{Key: row.Key, Label: "unset"})
			} else {
				chosen := choices[idx-1]
				updates = append(updates, config.OwnerUpdate{
					Provider: row.Provider,
					Account:  row.ConfigAccount,
					Owner:    chosen.ConfigValue,
				})
				summaries = append(summaries, savedSummary{Key: row.Key, Label: chosen.Label})
			}
			break
		}
	}

	if len(updates) == 0 {
		_, _ = fmt.Fprintln(out, "\nNo changes made.")
		return nil
	}

	if err := config.UpdateOwnersInFile(ownersPath, updates); err != nil {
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

	cfg, err := resolveOwnersConfig(deps, ownersPath)
	if err != nil {
		return err
	}
	row, err := parseOwnerTargetSpec(cfg, posArgs[0])
	if err != nil {
		return fmt.Errorf("owners clear: %w", err)
	}
	if err := config.UpdateOwnersInFile(ownersPath, []config.OwnerUpdate{{
		Provider: row.Provider,
		Account:  row.ConfigAccount,
		Owner:    "",
	}}); err != nil {
		return fmt.Errorf("owners clear: %w", err)
	}
	_, _ = fmt.Fprintf(out, "Cleared owner for %s in %s\n", row.Key, ownersPath)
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

func resolveOwnersConfig(deps OwnersDeps, ownersPath string) (*config.Config, error) {
	if deps.Config != nil && ownersPath == deps.OwnersPath {
		return deps.Config, nil
	}
	defaultPath, _ := config.DefaultOwnersPath()
	if defaultPath != "" && ownersPath == defaultPath {
		cfg := config.LoadOrEnv()
		if cfg.LoadWarning != "" {
			return nil, fmt.Errorf("owners: %s", cfg.LoadWarning)
		}
		return cfg, nil
	}
	cfg := &config.Config{}
	if err := config.MergeOwnersFromFile(cfg, ownersPath); err != nil {
		return nil, fmt.Errorf("owners: %w", err)
	}
	return cfg, nil
}

type ownerTargetRow struct {
	Provider        string
	ConfigAccount   string
	Key             string
	DisplayName     string
	ConfiguredOwner string
}

func collectOwnerTargets(cfg *config.Config, discover func(*config.Config) (targets.Discovery, error)) ([]ownerTargetRow, error) {
	var disc targets.Discovery
	if discover != nil {
		var err error
		disc, err = discover(cfg)
		if err != nil {
			return nil, fmt.Errorf("owners: discover providers: %w", err)
		}
	}
	runnable, _, err := targets.Resolve(cfg, disc, targets.Filter{}, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("owners: %w", err)
	}

	var rows []ownerTargetRow
	seen := make(map[string]bool)

	for _, t := range runnable {
		cfgAcct := t.DisplayAccount()
		key := t.Provider
		if cfgAcct != "" {
			key = t.Provider + ":" + cfgAcct
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		rows = append(rows, ownerTargetRow{
			Provider:        t.Provider,
			ConfigAccount:   cfgAcct,
			Key:             key,
			DisplayName:     targets.FormatDisplayName(t.Provider, cfgAcct),
			ConfiguredOwner: cfg.ResolveOwner(t.Provider, t.Account),
		})
	}

	// Include any configured owner entries not covered by discovered runnable targets.
	var extraKeys []string
	extraByKey := make(map[string]ownerTargetRow)
	for _, entry := range cfg.ConfiguredOwners() {
		key := entry.Provider
		display := targets.ProviderTitle(entry.Provider)
		if entry.Account != "" {
			key = entry.Provider + ":" + entry.Account
			display = targets.FormatDisplayName(entry.Provider, entry.Account)
		} else if entry.Provider == targets.ProviderAmazon || entry.Provider == targets.ProviderTarget {
			display = targets.ProviderTitle(entry.Provider) + " (default fallback)"
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		extraKeys = append(extraKeys, key)
		extraByKey[key] = ownerTargetRow{
			Provider:        entry.Provider,
			ConfigAccount:   entry.Account,
			Key:             key,
			DisplayName:     display,
			ConfiguredOwner: entry.Owner,
		}
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		rows = append(rows, extraByKey[k])
	}
	return rows, nil
}

func parseOwnerTargetSpec(cfg *config.Config, specStr string) (ownerTargetRow, error) {
	specs, err := targets.ParseSpecs(specStr, false)
	if err != nil {
		return ownerTargetRow{}, asUsageError(err)
	}
	if len(specs) != 1 {
		return ownerTargetRow{}, asUsageError(fmt.Errorf("expected a single target (e.g. costco, walmart, amazon:wife, target:default), got %q", specStr))
	}
	spec := specs[0]
	if !spec.HasAccount {
		if spec.Name == targets.ProviderAmazon || spec.Name == targets.ProviderTarget {
			return ownerTargetRow{
				Provider:        spec.Name,
				ConfigAccount:   "",
				Key:             spec.Name,
				DisplayName:     targets.ProviderTitle(spec.Name) + " (default fallback)",
				ConfiguredOwner: cfg.ResolveOwner(spec.Name, ""),
			}, nil
		}
		return ownerTargetRow{
			Provider:        spec.Name,
			ConfigAccount:   "",
			Key:             spec.Name,
			DisplayName:     targets.ProviderTitle(spec.Name),
			ConfiguredOwner: cfg.ResolveOwner(spec.Name, ""),
		}, nil
	}

	return ownerTargetRow{
		Provider:        spec.Name,
		ConfigAccount:   spec.Account,
		Key:             spec.Name + ":" + spec.Account,
		DisplayName:     targets.FormatDisplayName(spec.Name, spec.Account),
		ConfiguredOwner: cfg.ResolveOwner(spec.Name, spec.Account),
	}, nil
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

func canonicalConfigValue(resolved owners.ResolvedOwner, hh *monarch.Household) string {
	if resolved.IsShared || !resolved.Configured {
		return owners.SharedOwnerValue
	}
	if hh != nil {
		for _, u := range hh.Users {
			if u != nil && strings.TrimSpace(u.ID) == resolved.UserID {
				return owners.ConfigValueForUser(u, hh.Users)
			}
		}
	}
	return resolved.UserID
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
