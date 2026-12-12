package cli

import (
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/eshaffer321/itemize/internal/application/sync"
)

// preservingBoolFlag retains the last valid value when a repeated value is malformed.
type preservingBoolFlag struct{ value *bool }

func (f preservingBoolFlag) String() string {
	if f.value == nil {
		return "false"
	}
	return strconv.FormatBool(*f.value)
}

func (f preservingBoolFlag) IsBoolFlag() bool { return true }

func (f preservingBoolFlag) Set(value string) error {
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return err
	}
	*f.value = parsed
	return nil
}

func flagConsumesValue(f *flag.Flag) bool {
	b, isBool := f.Value.(interface{ IsBoolFlag() bool })
	return !isBool || !b.IsBoolFlag()
}

func trimFlagDashes(arg string) string {
	name := strings.TrimPrefix(arg, "-")
	return strings.TrimPrefix(name, "-")
}

// scanBoolFlag scans args for boolean flag name.
// When fs is non-nil, known non-boolean flags consume their next argument
// (preventing values like "--" or "-json" from being misinterpreted) and
// scanning stops at the first non-flag positional. When fs is nil, scanning
// continues across positionals because delegated commands can mix flags and
// positionals; "--" always terminates scanning.
// When defaultOnInvalid is true, malformed "=value" forms count as enabled
// so "-json=invalid" still emits a structured JSON error.
func scanBoolFlag(fs *flag.FlagSet, args []string, name string, defaultOnInvalid bool) bool {
	enabled := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if fs != nil && (arg == "-" || !strings.HasPrefix(arg, "-")) {
			break
		}
		if arg == "-"+name || arg == "--"+name {
			enabled = true
			continue
		}
		matched := false
		for _, prefix := range []string{"-" + name + "=", "--" + name + "="} {
			if strings.HasPrefix(arg, prefix) {
				matched = true
				if value, err := strconv.ParseBool(strings.TrimPrefix(arg, prefix)); err == nil {
					enabled = value
				} else if defaultOnInvalid {
					enabled = true
				}
				break
			}
		}
		if matched || fs == nil || !strings.HasPrefix(arg, "-") || arg == "-" || strings.Contains(arg, "=") {
			continue
		}
		if f := fs.Lookup(trimFlagDashes(arg)); f != nil && flagConsumesValue(f) && i+1 < len(args) {
			i++
		}
	}
	return enabled
}

// resolveFlagJSON returns the effective JSON mode after fs.Parse(args):
// the parsed flag value when parsing succeeded or accepted any -json flag,
// and a flag-aware scan when parsing failed before any -json flag was accepted.
func resolveFlagJSON(fs *flag.FlagSet, args []string, parsed bool, parseErr error) bool {
	if parseErr == nil {
		return parsed
	}
	jsonSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "json" {
			jsonSet = true
		}
	})
	if jsonSet {
		return parsed
	}
	return scanBoolFlag(fs, args, "json", true)
}

// parseFlagsAndPositionals separates flags and positional arguments so flags may
// appear either before or after positionals, returning the extracted flag tokens
// so callers can resolve JSON hints on parse errors.
func parseFlagsAndPositionals(fs *flag.FlagSet, args []string) (pos, flagArgs []string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flagArgs = append(flagArgs, arg)
			if !strings.Contains(arg, "=") {
				if f := fs.Lookup(trimFlagDashes(arg)); f != nil && flagConsumesValue(f) && i+1 < len(args) {
					i++
					flagArgs = append(flagArgs, args[i])
				}
			}
			continue
		}
		pos = append(pos, arg)
	}

	if err := fs.Parse(flagArgs); err != nil {
		return nil, flagArgs, err
	}
	return pos, flagArgs, nil
}

// SyncFlags are common flags for all sync commands
type SyncFlags struct {
	DryRun               bool
	LookbackDays         int
	MaxOrders            int
	Force                bool
	Verbose              bool
	NoCache              bool
	OrderID              string
	Account              string
	CookieFile           string
	CookieFileSet        bool
	ListAccounts         bool
	ImportBrowserProfile string
	PlaywrightRoot       string
	Headless             bool
	SkipAuthCheck        bool
	ExtraArgs            []string
	Interactive          bool
	ReviewLow            bool
	JSON                 bool
	jsonHint             bool
}

// ParseSyncFlags parses common sync flags from args using an isolated FlagSet.
func ParseSyncFlags(providerName string, args []string, errOut io.Writer) (SyncFlags, error) {
	var flags SyncFlags
	fs := flag.NewFlagSet(providerName, flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)

	fs.BoolVar(&flags.DryRun, "dry-run", false, "Run without making changes")
	fs.IntVar(&flags.LookbackDays, "days", 14, "Number of days to look back")
	fs.IntVar(&flags.MaxOrders, "max", 0, "Maximum orders to process (0 = all)")
	fs.BoolVar(&flags.Force, "force", false, "Force reprocess already processed orders")
	fs.BoolVar(&flags.Verbose, "verbose", false, "Verbose output")
	fs.BoolVar(&flags.Interactive, "interactive", false, "Review each categorization before it is written (approve/edit/skip/quit)")
	fs.BoolVar(&flags.ReviewLow, "review-low", false, "Like -interactive but only prompt for orders with a low-confidence LLM item")
	fs.BoolVar(&flags.NoCache, "no-cache", false, "Bypass persistent item categorization cache for this run")
	fs.Var(preservingBoolFlag{value: &flags.JSON}, "json", "Emit structured JSON output on stdout")
	fs.StringVar(&flags.OrderID, "order-id", "", "Process only this specific order ID (limits blast radius)")
	fs.StringVar(&flags.Account, "account", "", "Amazon cookie account name (overrides AMAZON_ACCOUNT_NAME; run -list-accounts to see saved accounts)")
	fs.StringVar(&flags.CookieFile, "cookie-file", "", "Explicit cookie file for amazon (overrides AMAZON_COOKIE_FILE) or homedepot (overrides HOMEDEPOT_COOKIE_FILE)")
	fs.BoolVar(&flags.ListAccounts, "list-accounts", false, "List saved Amazon cookie accounts and exit")
	fs.StringVar(&flags.ImportBrowserProfile, "import-browser-profile", "", "Import Amazon cookies from an isolated non-default Chromium browser profile and exit")
	fs.StringVar(&flags.PlaywrightRoot, "playwright-root", "", "Deprecated no-op (Playwright is no longer required; will be removed in a future release)")
	fs.BoolVar(&flags.Headless, "headless", false, "Run Amazon browser profile import headlessly")
	fs.BoolVar(&flags.SkipAuthCheck, "skip-auth-check", false, "Skip Amazon auth validation after importing cookies")

	fs.Usage = func() {
		if providerName == "amazon" {
			PrintAmazonUsage(errOut)
			return
		}
		_, _ = fmt.Fprintln(errOut, "Usage: itemize <command> [flags]")
		_, _ = fmt.Fprintln(errOut)
		_, _ = fmt.Fprintln(errOut, "Sync Flags:")
		fs.PrintDefaults()
		_, _ = fmt.Fprintln(errOut)
		_, _ = fmt.Fprintln(errOut, "Environment Variables:")
		_, _ = fmt.Fprintln(errOut, "  MONARCH_COOKIE               Monarch browser session cookie override (or run 'itemize connect monarch')")
		_, _ = fmt.Fprintln(errOut, "  OPENAI_API_KEY               OpenAI API key")
		_, _ = fmt.Fprintln(errOut, "  OPENAI_DECISIONS_MODEL       Model override for CATEGORIZER_PROVIDER=openai-decisions")
		_, _ = fmt.Fprintln(errOut, "  OPENAI_BASE_URL              Custom OpenAI-compatible endpoint (e.g. http://localhost:11434/v1)")
		_, _ = fmt.Fprintln(errOut, "  CHATGPT_MODEL                Model override for CATEGORIZER_PROVIDER=chatgpt")
		_, _ = fmt.Fprintln(errOut, "  OPENROUTER_API_KEY           OpenRouter API key (or run 'itemize auth login openrouter')")
		_, _ = fmt.Fprintln(errOut, "  OPENROUTER_MODEL             OpenRouter model override (default openrouter/free)")
		_, _ = fmt.Fprintln(errOut, "  ANTHROPIC_API_KEY            Anthropic Claude API key")
		_, _ = fmt.Fprintln(errOut, "  GEMINI_API_KEY               Google AI Studio (Gemini) API key")
		_, _ = fmt.Fprintln(errOut, "  GEMINI_MODEL                 Gemini model override (default gemini-3.5-flash-lite)")
		_, _ = fmt.Fprintln(errOut, "  CATEGORIZER_PROVIDER         Force backend: 'openai', 'openai-decisions', 'chatgpt', 'openrouter', 'anthropic', 'gemini', 'claude-cli', 'agy-cli', 'ollama', or 'lmstudio'")
		_, _ = fmt.Fprintln(errOut, "  CATEGORIZER_REVIEW_THRESHOLD Override low-confidence threshold in (0, 1]")
		_, _ = fmt.Fprintln(errOut, "  CATEGORIZER_EXPLICIT_REVIEW  Enable/disable explicit review choices ('true'/'false')")
		_, _ = fmt.Fprintln(errOut, "  CLAUDE_CLI_MODEL             Model override for CATEGORIZER_PROVIDER=claude-cli")
		_, _ = fmt.Fprintln(errOut, "  CLAUDE_CLI_BINARY            Custom binary path for CATEGORIZER_PROVIDER=claude-cli")
		_, _ = fmt.Fprintln(errOut, "  AGY_CLI_MODEL                Model override for CATEGORIZER_PROVIDER=agy-cli")
		_, _ = fmt.Fprintln(errOut, "  AGY_CLI_BINARY               Custom binary path for CATEGORIZER_PROVIDER=agy-cli")
		_, _ = fmt.Fprintln(errOut, "  ITEMIZE_NO_TELEMETRY         Set to 1 to disable anonymous usage telemetry")
		_, _ = fmt.Fprintln(errOut)
		_, _ = fmt.Fprintln(errOut, "Provider-Specific Environment Variables:")
		_, _ = fmt.Fprintln(errOut, "  AMAZON_ACCOUNT_NAME        Amazon cookie account name (optional)")
		_, _ = fmt.Fprintln(errOut, "                             Run 'itemize connect amazon -account <name>' first")
		_, _ = fmt.Fprintln(errOut, "  AMAZON_COOKIE_FILE         Explicit amazon-go cookie file (optional)")
	}

	err := fs.Parse(args)
	flags.jsonHint = resolveFlagJSON(fs, args, flags.JSON, err)
	if err != nil {
		return flags, err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "cookie-file" {
			flags.CookieFileSet = true
		}
	})
	flags.ExtraArgs = fs.Args()
	return flags, nil
}

// PrintAmazonUsage keeps the guided setup path prominent and moves the
// implementation-level authentication controls below normal sync options.
func PrintAmazonUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = fmt.Fprint(w, `Usage:
  itemize amazon setup -account <name>
  itemize amazon returns -account <name>
  itemize amazon -account <name> [sync options]

First-time setup:
  setup                    Creates a browser profile and opens Chromium for Amazon sign-in
  -account string          Name used to save and select this Amazon account

Account management:
  -list-accounts           List saved Amazon accounts

Direct Amazon data:
  returns                  Print Amazon return/refund records as JSON; does not write to Monarch

Sync options:
  -dry-run                 Preview without making Monarch changes
  -days int                Number of days to look back (default 14)
  -max int                 Maximum orders to process (0 = all)
  -order-id string         Process only one order
  -force                   Reprocess previously processed orders
  -no-cache                Bypass persistent item categorization cache
  -interactive             Review each categorization before writing (approve/edit/skip/quit)
  -review-low              Only review orders with a low-confidence LLM item
  -json                    Emit structured JSON output on stdout
  -verbose                 Show debug diagnostics

Advanced authentication:
  -import-browser-profile string
                            Import cookies from a specific Chromium browser profile
  -playwright-root string   Deprecated no-op (Playwright is no longer required)
  -cookie-file string       Explicit Amazon or Home Depot cookie file
  -headless                 Run profile import headlessly
  -skip-auth-check          Skip validation after importing cookies

Examples:
  itemize amazon setup -account wife
  itemize amazon returns -account wife
  itemize amazon -account wife -dry-run -days 14 -max 1
`)
}

// ToSyncOptions converts SyncFlags to sync.Options
func (f SyncFlags) ToSyncOptions() sync.Options {
	return sync.Options{
		DryRun:       f.DryRun,
		LookbackDays: f.LookbackDays,
		MaxOrders:    f.MaxOrders,
		Force:        f.Force,
		Verbose:      f.Verbose,
		OrderID:      f.OrderID,
	}
}
