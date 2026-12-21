package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

const (
	connectCleanupTimeout = 5 * time.Second
)

// ConnectDeps supplies injectable dependencies for `itemize connect` and `itemize disconnect`.
type ConnectDeps struct {
	Store      credentials.Store
	Service    *appconnect.Service
	IsTerminal func(r io.Reader) bool
}

// ConnectJSONOutput is the structured JSON output for `itemize connect <target> -json`.
type ConnectJSONOutput struct {
	OK         bool                          `json:"ok"`
	Command    string                        `json:"command"`
	Connection *appconnect.ConnectionSummary `json:"connection"`
}

// DisconnectJSONOutput is the structured JSON output for `itemize disconnect <target> -json`.
type DisconnectJSONOutput struct {
	OK              bool   `json:"ok"`
	Command         string `json:"command"`
	Target          string `json:"target"`
	Account         string `json:"account,omitempty"`
	StorageLocation string `json:"storage_location,omitempty"`
}

var defaultConnectTargetNames = []string{
	connectadapter.TargetAmazon,
	connectadapter.TargetCostco,
	connectadapter.TargetMonarch,
	connectadapter.TargetWalmart,
}

func availableConnectTargetNames(svc *appconnect.Service) []string {
	if svc == nil {
		return defaultConnectTargetNames
	}
	descs := svc.TargetDescriptors()
	names := make([]string, 0, len(descs))
	for _, desc := range descs {
		names = append(names, desc.Name)
	}
	return names
}

func formatAvailableTargetsSuffix(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf(" (available: %s)", strings.Join(names, ", "))
}

func newDefaultConnectService(cfg *config.Config, store credentials.Store, logger *slog.Logger) *appconnect.Service {
	if store == nil {
		store = credentials.DefaultStore(logger)
	}
	svc := appconnect.NewService(logger)
	svc.Register(connectadapter.NewMonarchConnector(cfg, store, logger))
	svc.Register(connectadapter.NewAmazonConnector(cfg, logger))
	svc.Register(connectadapter.NewWalmartConnector(logger))
	svc.Register(connectadapter.NewCostcoConnector(cfg, logger))
	return svc
}

func withConnectSignals(
	ctx context.Context,
	svc *appconnect.Service,
	ownsService bool,
	flowID *string,
) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	cleanup := func() {
		stopSig()
		if svc == nil {
			return
		}
		if ownsService {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), connectCleanupTimeout)
			defer cancel()
			_ = svc.CancelAllFlows(cleanupCtx)
			return
		}
		if flowID != nil && *flowID != "" {
			_ = svc.CancelFlow(*flowID)
		}
	}
	return sigCtx, cleanup
}

// RunConnectWithConfig executes `itemize connect <target>` with production dependencies.
func RunConnectWithConfig(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	args []string,
	in io.Reader,
	out, errOut io.Writer,
) error {
	store := credentials.DefaultStore(logger)
	return RunConnectCommand(ctx, cfg, ConnectDeps{
		Store:      store,
		IsTerminal: isReaderTerminal,
	}, logger, args, in, out, errOut)
}

// RunDisconnectWithConfig executes `itemize disconnect <target>` with production dependencies.
func RunDisconnectWithConfig(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	args []string,
	out, errOut io.Writer,
) error {
	store := credentials.DefaultStore(logger)
	svc := newDefaultConnectService(cfg, store, logger)
	return RunDisconnectCommand(ctx, cfg, ConnectDeps{
		Store:   store,
		Service: svc,
	}, logger, args, out, errOut)
}

// RunConnectCommand executes `itemize connect <target> [flags]`.
func RunConnectCommand(
	ctx context.Context,
	cfg *config.Config,
	deps ConnectDeps,
	logger *slog.Logger,
	args []string,
	in io.Reader,
	out, errOut io.Writer,
) (resultErr error) {
	if in == nil {
		in = strings.NewReader("")
	}
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	var (
		account     string
		browserPath string
		pasteMode   bool
		timeout     time.Duration
		jsonOut     bool
	)

	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&account, "account", "", "Account name for multi-account targets (e.g. amazon, costco)")
	fs.StringVar(&browserPath, "browser", "", "Path to a Chromium-family browser binary")
	fs.BoolVar(&pasteMode, "paste", false, "Read credentials from stdin instead of opening a browser (monarch/walmart: Cookie/cURL; costco: OAuth token JSON)")
	fs.DurationVar(&timeout, "timeout", appconnect.DefaultFlowTimeout, "Maximum time to wait for sign-in")
	fs.Var(preservingBoolFlag{value: &jsonOut}, "json", "Emit structured JSON output on stdout")
	fs.Usage = func() { printConnectUsage(errOut) }

	jsonMode := false
	defer wrapJSONMode(&resultErr, &jsonMode)

	if len(args) > 0 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help" || args[0] == "help") {
		printConnectUsage(out)
		return flag.ErrHelp
	}

	pos, flagArgs, err := parseFlagsAndPositionals(fs, args)
	jsonMode = resolveFlagJSON(fs, flagArgs, jsonOut, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return asUsageError(err)
	}
	if len(pos) == 0 {
		printConnectUsage(errOut)
		return newUsageError("connect: <target> is required%s", formatAvailableTargetsSuffix(availableConnectTargetNames(deps.Service)))
	}
	if len(pos) > 1 {
		return newUsageError("connect: unexpected positional arguments: %s", strings.Join(pos[1:], " "))
	}
	if timeout <= 0 {
		return newUsageError("connect: -timeout must be positive")
	}
	if pasteMode && strings.TrimSpace(browserPath) != "" {
		return newUsageError("connect: cannot combine -paste with -browser")
	}

	target := strings.ToLower(strings.TrimSpace(pos[0]))
	svc := deps.Service
	ownsService := svc == nil
	if svc == nil {
		svc = newDefaultConnectService(cfg, deps.Store, logger)
	}
	isTerm := deps.IsTerminal
	if isTerm == nil {
		isTerm = isReaderTerminal
	}

	var startedFlowID string
	sigCtx, cleanup := withConnectSignals(ctx, svc, ownsService, &startedFlowID)
	defer cleanup()

	var pasteInput string
	flowTimeout := timeout
	if pasteMode {
		// Validate target & paste support before blocking on stdin.
		if err := validateConnectPasteTarget(svc, target, account); err != nil {
			return err
		}
		pasteDeadline := time.Now().Add(timeout)
		pasteCtx, pasteCancel := context.WithDeadline(sigCtx, pasteDeadline)
		rawPaste, readErr := readConnectPasteInput(pasteCtx, in, isTerm(in), connectadapter.MaxPasteBytes, func() {
			if target == connectadapter.TargetCostco {
				_, _ = fmt.Fprintf(errOut, "Paste the Costco OAuth token JSON response from DevTools (input hidden), then press %s:\n", connectPasteEOFHint)
				return
			}
			_, _ = fmt.Fprintf(errOut, "Paste your Cookie header or DevTools 'Copy as cURL (bash)' command (input hidden), then press %s:\n", connectPasteEOFHint)
		})
		pasteCancel()
		if readErr != nil {
			if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				return readErr
			}
			return fmt.Errorf("read pasted credential input: %w", readErr)
		}
		pasteInput = rawPaste
		if strings.TrimSpace(pasteInput) == "" {
			return newUsageError("connect: -paste requires non-empty input on stdin")
		}
		flowTimeout = time.Until(pasteDeadline)
		if flowTimeout <= 0 {
			return context.DeadlineExceeded
		}
	}

	statusOut := out
	if jsonOut {
		statusOut = errOut
	}

	var (
		statusMu     sync.Mutex
		statusClosed bool
	)
	defer func() {
		statusMu.Lock()
		statusClosed = true
		statusMu.Unlock()
	}()

	req := appconnect.Request{
		Target:      target,
		Account:     strings.TrimSpace(account),
		BrowserPath: strings.TrimSpace(browserPath),
		PasteInput:  pasteInput,
		Timeout:     flowTimeout,
		OnStatus: func(ev appconnect.StatusEvent) {
			if ev.Message == "" || ev.State == appconnect.StateCompleted {
				return
			}
			statusMu.Lock()
			defer statusMu.Unlock()
			if statusClosed {
				return
			}
			_, _ = fmt.Fprintln(statusOut, ev.Message)
		},
	}

	snap, err := svc.Start(sigCtx, req)
	if err != nil {
		return classifyConnectStartError(err)
	}
	startedFlowID = snap.ID
	summary, err := svc.Wait(sigCtx, snap.ID)
	if err != nil {
		return err
	}

	if jsonOut {
		return writeJSON(out, ConnectJSONOutput{
			OK:         true,
			Command:    "connect",
			Connection: summary,
		})
	}
	return writeConnectSummary(out, cfg, summary)
}

// RunDisconnectCommand executes `itemize disconnect <target> [-account <name>] [-json]`.
func RunDisconnectCommand(
	ctx context.Context,
	cfg *config.Config,
	deps ConnectDeps,
	logger *slog.Logger,
	args []string,
	out, errOut io.Writer,
) (resultErr error) {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	var (
		account string
		jsonOut bool
	)
	fs := flag.NewFlagSet("disconnect", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&account, "account", "", "Account name for multi-account targets (e.g. amazon, costco)")
	fs.Var(preservingBoolFlag{value: &jsonOut}, "json", "Emit structured JSON output on stdout")
	fs.Usage = func() { printDisconnectUsage(errOut) }

	jsonMode := false
	defer wrapJSONMode(&resultErr, &jsonMode)

	if len(args) > 0 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help" || args[0] == "help") {
		printDisconnectUsage(out)
		return flag.ErrHelp
	}

	pos, flagArgs, err := parseFlagsAndPositionals(fs, args)
	jsonMode = resolveFlagJSON(fs, flagArgs, jsonOut, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return asUsageError(err)
	}
	if len(pos) == 0 {
		printDisconnectUsage(errOut)
		return newUsageError("disconnect: <target> is required%s", formatAvailableTargetsSuffix(availableConnectTargetNames(deps.Service)))
	}
	if len(pos) > 1 {
		return newUsageError("disconnect: unexpected positional arguments: %s", strings.Join(pos[1:], " "))
	}

	target := strings.ToLower(strings.TrimSpace(pos[0]))
	acct := strings.TrimSpace(account)
	svc := deps.Service
	if svc == nil {
		svc = newDefaultConnectService(cfg, deps.Store, logger)
	}

	summary, err := svc.Disconnect(ctx, target, acct)
	if err != nil {
		return classifyConnectStartError(err)
	}

	if jsonOut {
		return writeJSON(out, DisconnectJSONOutput{
			OK:              true,
			Command:         "disconnect",
			Target:          summary.Target,
			Account:         summary.Account,
			StorageLocation: summary.StorageLocation,
		})
	}
	switch {
	case summary.Account != "":
		_, err = fmt.Fprintf(out, "Disconnected %s (%s).\n", summary.Target, summary.Account)
	case summary.StorageLocation != "":
		_, err = fmt.Fprintf(out, "Disconnected %s (%s).\n", summary.Target, summary.StorageLocation)
	default:
		_, err = fmt.Fprintf(out, "Disconnected %s.\n", summary.Target)
	}
	return err
}

func validateConnectPasteTarget(svc *appconnect.Service, target, account string) error {
	descs := svc.TargetDescriptors()
	available := make([]string, 0, len(descs))
	for _, desc := range descs {
		available = append(available, desc.Name)
		if desc.Name == target {
			if !desc.SupportsPaste {
				return asUsageError(fmt.Errorf("%w: %s", appconnect.ErrPasteUnsupported, target))
			}
			acct := strings.TrimSpace(account)
			if !desc.SupportsAccounts && acct != "" {
				return asUsageError(appconnect.ErrAccountUnsupported)
			}
			if err := targets.ValidateAccountName(target, acct); err != nil {
				return asUsageError(err)
			}
			return nil
		}
	}
	return asUsageError(fmt.Errorf("%w: %q%s", appconnect.ErrUnknownTarget, target, formatAvailableTargetsSuffix(available)))
}

func classifyConnectStartError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, appconnect.ErrUnknownTarget) ||
		errors.Is(err, appconnect.ErrPasteUnsupported) ||
		errors.Is(err, appconnect.ErrAccountUnsupported) ||
		errors.Is(err, appconnect.ErrAccountRequired) ||
		errors.Is(err, appconnect.ErrInvalidAccountName) ||
		strings.Contains(strings.ToLower(err.Error()), "cannot combine -paste with -browser") {
		return asUsageError(err)
	}
	return err
}

func writeConnectSummary(out io.Writer, cfg *config.Config, s *appconnect.ConnectionSummary) error {
	if s == nil {
		return nil
	}
	var label string
	if s.Account != "" {
		label = fmt.Sprintf("%s (%s)", s.Target, s.Account)
	} else {
		label = s.Target
	}
	if s.StorageLocation != "" {
		if _, err := fmt.Fprintf(out, "Connected %s [%s: %s].\n", label, s.StorageBackend, s.StorageLocation); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(out, "Connected %s [%s].\n", label, s.StorageBackend); err != nil {
			return err
		}
	}
	if cats, ok := s.Details["categories"].(int); ok && cats > 0 {
		if _, err := fmt.Fprintf(out, "Verified live Monarch session (%d categories).\n", cats); err != nil {
			return err
		}
	}
	if cookies, ok := s.Details["cookies"].(int); ok && cookies > 0 {
		switch s.Target {
		case connectadapter.TargetAmazon:
			if _, err := fmt.Fprintf(out, "Saved %d Amazon cookies.\n", cookies); err != nil {
				return err
			}
		case connectadapter.TargetWalmart:
			if _, err := fmt.Fprintf(out, "Saved %d Walmart cookies.\n", cookies); err != nil {
				return err
			}
		}
	}
	if s.Target == connectadapter.TargetCostco {
		if !s.ExpiresAt.IsZero() {
			if _, err := fmt.Fprintf(out, "Verified live Costco session (access token expires %s; refresh token saved).\n", s.ExpiresAt.Local().Format("2006-01-02 15:04 MST")); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintln(out, "Verified live Costco session."); err != nil {
				return err
			}
		}
	}
	if s.ShadowWarning != "" {
		if _, err := fmt.Fprintf(out, "Warning: %s\n", s.ShadowWarning); err != nil {
			return err
		}
	}
	switch s.Target {
	case connectadapter.TargetMonarch:
		_, err := fmt.Fprintln(out, "Next: run 'itemize doctor' to verify Monarch and your providers.")
		return err
	case connectadapter.TargetAmazon:
		if s.Account != "" {
			_, err := fmt.Fprintf(out, "Next: test safely with:\n  itemize amazon -account %s -dry-run -days 14 -max 1\n", s.Account)
			return err
		}
		_, err := fmt.Fprintln(out, "Next: test safely with:\n  itemize amazon -dry-run -days 14 -max 1")
		return err
	case connectadapter.TargetWalmart:
		_, err := fmt.Fprintln(out, "Next: test safely with:\n  itemize walmart -dry-run -days 14 -max 1")
		return err
	case connectadapter.TargetCostco:
		if s.Account != "" {
			_, err := fmt.Fprintf(out, "Next: test safely with:\n  itemize costco -account %s -dry-run -days 14 -max 1\n", s.Account)
			return err
		}
		if configuredAcct := config.ConfiguredAccountName(cfg, targets.ProviderCostco); configuredAcct != "" {
			hasNamedDefault, err := connectadapter.HasCostcoNamedDefault()
			if err == nil && !hasNamedDefault {
				if configuredAcct != "default" {
					_, err := fmt.Fprintf(out, "Note: providers.costco.account_name is set to %q, so bare 'itemize costco' targets that account.\nNext: test this legacy ~/.costco/ session safely with:\n  itemize costco -account default -dry-run -days 14 -max 1\n", configuredAcct)
					return err
				}
			} else {
				_, err := fmt.Fprintf(out, "Note: providers.costco.account_name is set to %q, so bare 'itemize costco' targets that account.\nNext: clear providers.costco.account_name / COSTCO_ACCOUNT_NAME to test this legacy ~/.costco/ session with:\n  itemize costco -dry-run -days 14 -max 1\n", configuredAcct)
				return err
			}
		}
		_, err := fmt.Fprintln(out, "Next: test safely with:\n  itemize costco -dry-run -days 14 -max 1")
		return err
	default:
		return nil
	}
}

func printConnectUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage:
  itemize connect <target> [flags]

Guides human-in-the-loop sign-in using your locally installed Chromium browser
(Chrome, Brave, Edge, Chromium, Arc, or Vivaldi) with zero Playwright/Node
dependencies, validates the session live, and saves it securely.

Targets:
  monarch   Sign in to app.monarch.com and save session cookie to OS keyring (or 0600 file fallback)
  amazon    Sign in to amazon.com in a persistent profile and save cookies to ~/.amazon-go/
  walmart   Sign in to walmart.com in an ephemeral profile and save cookies to ~/.walmart-api/cookies.json
  costco    Sign in to costco.com in an ephemeral profile and save OAuth tokens to ~/.costco/ (or ~/.costco/accounts/<account>/)

Flags:
  -account string   Account name for multi-account targets (amazon defaults to "default"; costco omits for legacy ~/.costco/)
  -browser string   Explicit path to a Chromium-family browser binary
  -paste            Read credentials from stdin (monarch/walmart: Cookie/cURL; costco: OAuth token JSON)
  -timeout duration Maximum wait time for sign-in (default 5m)
  -json             Emit structured JSON output on stdout (progress routed to stderr)

Examples:
  itemize connect monarch
  pbpaste | itemize connect monarch -paste
  itemize connect amazon -account default
  itemize connect amazon -account wife
  itemize connect walmart
  pbpaste | itemize connect walmart -paste
  itemize connect costco
  itemize connect costco -account partner
  pbpaste | itemize connect costco -account partner -paste
`)
}

func printDisconnectUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage:
  itemize disconnect <target> [flags]

Removes saved session credentials for a connected target. For Amazon, only the
cookie snapshot (~/.amazon-go/cookies-<account>.json) is deleted; the browser
profile under ~/.itemize/amazon/<account> is preserved for faster re-login.

Targets:
  monarch   Remove saved Monarch session from OS keyring / fallback file
  amazon    Remove saved Amazon cookie file for -account (default: "default")
  walmart   Remove saved Walmart cookie file (~/.walmart-api/cookies.json)
  costco    Remove saved Costco OAuth token file (~/.costco/tokens.json or ~/.costco/accounts/<account>/tokens.json)

Flags:
  -account string   Account name for multi-account targets (amazon defaults to "default"; costco omits for legacy ~/.costco/)
  -json             Emit structured JSON output on stdout
`)
}
