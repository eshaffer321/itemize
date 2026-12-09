package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"text/tabwriter"

	undosvc "github.com/eshaffer321/itemize/internal/application/undo"
)

// UndoService is the slice of the undo service the CLI needs.
type UndoService interface {
	Plan(ctx context.Context, opts undosvc.Options) (*undosvc.Plan, error)
	Apply(ctx context.Context, plan *undosvc.Plan) (*undosvc.ApplyResult, error)
}

// UndoDeps are the injectable dependencies of `itemize undo`.
type UndoDeps struct {
	Service    UndoService
	Logger     *slog.Logger
	IsTerminal func(in io.Reader) bool
}

type undoParsedArgs struct {
	orderID  string
	last     bool
	provider string
	dryRun   bool
	yes      bool
	help     bool
}

// parseUndoArgs parses `itemize undo` flags in any position (before or after <order-id>).
func parseUndoArgs(args []string) (undoParsedArgs, error) {
	var parsed undoParsedArgs
	var posArgs []string
	afterDoubleDash := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if afterDoubleDash {
			posArgs = append(posArgs, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			posArgs = append(posArgs, arg)
			continue
		}

		name := strings.TrimPrefix(arg, "--")
		if name == arg {
			name = strings.TrimPrefix(arg, "-")
		}
		val := ""
		hasVal := false
		if eqIdx := strings.IndexByte(name, '='); eqIdx >= 0 {
			val = name[eqIdx+1:]
			name = name[:eqIdx]
			hasVal = true
		}

		parseBoolFlag := func() (bool, error) {
			if !hasVal {
				return true, nil
			}
			b, err := strconv.ParseBool(val)
			if err != nil {
				return false, fmt.Errorf("undo: invalid boolean value %q for -%s", val, name)
			}
			return b, nil
		}

		switch name {
		case "h", "help":
			parsed.help = true
			return parsed, nil
		case "dry-run":
			b, err := parseBoolFlag()
			if err != nil {
				return parsed, err
			}
			parsed.dryRun = b
		case "yes", "y":
			b, err := parseBoolFlag()
			if err != nil {
				return parsed, err
			}
			parsed.yes = b
		case "last":
			b, err := parseBoolFlag()
			if err != nil {
				return parsed, err
			}
			parsed.last = b
		case "verbose":
			if _, err := parseBoolFlag(); err != nil {
				return parsed, err
			}
		case "provider":
			if !hasVal {
				if i+1 >= len(args) {
					return parsed, errors.New("undo: -provider requires a value")
				}
				i++
				val = args[i]
			}
			parsed.provider = strings.TrimSpace(val)
			if parsed.provider == "" {
				return parsed, errors.New("undo: -provider value cannot be empty")
			}
		default:
			return parsed, fmt.Errorf("undo: unknown flag %q", arg)
		}
	}

	if len(posArgs) > 1 {
		return parsed, fmt.Errorf("undo: unexpected arguments: %s", strings.Join(posArgs[1:], " "))
	}
	if len(posArgs) == 1 {
		parsed.orderID = strings.TrimSpace(posArgs[0])
	}
	if parsed.last && parsed.orderID != "" {
		return parsed, errors.New("undo: cannot specify both an order ID and -last")
	}
	if !parsed.last && parsed.orderID == "" {
		return parsed, errors.New("undo: order ID or -last is required (run 'itemize undo -h' for usage)")
	}
	if parsed.provider != "" && !parsed.last {
		return parsed, errors.New("undo: -provider can only be used with -last")
	}
	return parsed, nil
}

// RunUndoCommand executes `itemize undo`.
func RunUndoCommand(ctx context.Context, deps UndoDeps, args []string, in io.Reader, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	parsed, err := parseUndoArgs(args)
	if err != nil {
		return asUsageError(err)
	}
	if parsed.help {
		printUndoUsage(out)
		return nil
	}

	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	isTerm := deps.IsTerminal
	if isTerm == nil {
		isTerm = isReaderTerminal
	}

	// Fail fast before any Monarch API call if confirmation would be impossible.
	if !parsed.dryRun && !parsed.yes && !isTerm(in) {
		return errors.New("undo: stdin is not a terminal; pass -yes to apply without confirmation or -dry-run to preview")
	}
	if deps.Service == nil {
		return errors.New("undo: service is not configured")
	}

	logger.Info("Planning undo", "order_id", parsed.orderID, "last", parsed.last, "provider", parsed.provider)
	plan, err := deps.Service.Plan(ctx, undosvc.Options{
		OrderID:  parsed.orderID,
		Last:     parsed.last,
		Provider: parsed.provider,
	})
	if err != nil {
		return fmt.Errorf("undo: %w", err)
	}

	printUndoPlan(out, plan)

	if parsed.dryRun {
		_, _ = fmt.Fprintln(out, "\nDry run: no Monarch or database changes made.")
		return nil
	}

	if !parsed.yes {
		ok, err := confirmUndo(in, out, plan.OrderID)
		if err != nil {
			return err
		}
		if !ok {
			_, _ = fmt.Fprintln(out, "Aborted; nothing changed.")
			return nil
		}
	}

	res, err := deps.Service.Apply(ctx, plan)
	if err != nil {
		return fmt.Errorf("undo: %w", err)
	}

	_, _ = fmt.Fprintf(out, "\nReverted order %s: %d transaction(s) restored", res.OrderID, res.TransactionsRestored)
	if res.TransactionsUnsplit > 0 {
		_, _ = fmt.Fprintf(out, " (%d unsplit)", res.TransactionsUnsplit)
	}
	if res.LocalStateReset {
		_, _ = fmt.Fprint(out, "; local dedup state reset (eligible to re-sync without -force)")
	}
	_, _ = fmt.Fprintln(out, ".")
	return nil
}

func confirmUndo(in io.Reader, out io.Writer, orderID string) (bool, error) {
	_, _ = fmt.Fprintf(out, "\nRevert order %s in Monarch and reset local state? [y/N]: ", orderID)
	if in == nil {
		return false, nil
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("undo: read confirmation: %w", err)
	}
	if errors.Is(err, io.EOF) && line == "" {
		return false, nil
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

func printUndoPlan(out io.Writer, plan *undosvc.Plan) {
	orderDate := "unknown"
	if !plan.OrderDate.IsZero() {
		orderDate = plan.OrderDate.Format("2006-01-02")
	}
	_, _ = fmt.Fprintf(out, "Order: %s (%s, %s, $%.2f, status=%s)\n",
		plan.OrderID,
		displayOr(plan.Provider, "unknown"),
		orderDate,
		plan.OrderTotal,
		plan.Status,
	)

	if len(plan.Actions) == 0 {
		_, _ = fmt.Fprintln(out, "Monarch changes: none")
	} else {
		_, _ = fmt.Fprintln(out, "\nPlanned Monarch actions:")
		for _, a := range plan.Actions {
			txID := displayOr(a.TargetTransactionID, a.TransactionID)
			desc := txID
			if a.MerchantName != "" || a.Amount != 0 || a.Date != "" {
				desc = fmt.Sprintf("%s (%s, $%.2f, %s)", txID, displayOr(a.MerchantName, "unknown"), math.Abs(a.Amount), displayOr(a.Date, "unknown"))
			}
			_, _ = fmt.Fprintf(out, "  - [%s] %s (%s)\n", a.Role, desc, a.Kind)
			if len(a.Changes) > 0 {
				tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				for _, ch := range a.Changes {
					_, _ = fmt.Fprintf(tw, "      %s:\t%s\t->\t%s\n", ch.Field, ch.Before, ch.After)
				}
				_ = tw.Flush()
			}
			for _, w := range a.Warnings {
				_, _ = fmt.Fprintf(out, "      WARNING: %s\n", w)
			}
		}
	}

	for _, w := range plan.Warnings {
		_, _ = fmt.Fprintf(out, "\nWARNING: %s\n", w)
	}
	_, _ = fmt.Fprintln(out, "\nLocal state reset: processing_records status -> reverted (eligible to re-sync without -force)")
}

func printUndoUsage(out io.Writer) {
	_, _ = fmt.Fprint(out, `Usage:
  itemize undo <order-id> [-dry-run] [-yes] [-verbose]
  itemize undo -last [-provider <name>] [-dry-run] [-yes] [-verbose]

Revert Monarch transaction updates/splits for a previously synced order and reset
its local deduplication state so it can be re-synced without -force.

Flags:
  -last            Revert the most recently processed non-dry-run order
  -provider name   Filter -last to a specific provider (walmart, costco, amazon, target, homedepot)
  -dry-run         Preview planned Monarch and database changes without writing
  -yes             Apply changes without an interactive confirmation prompt
  -verbose         Enable verbose debug logging
`)
}
