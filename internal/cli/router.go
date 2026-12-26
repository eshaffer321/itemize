package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	appcache "github.com/eshaffer321/itemize/internal/application/cache"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
	"github.com/eshaffer321/itemize/internal/version"
)

// RouterDeps holds injectable dependencies for CLI command dispatch.
// Nil fields are filled with production defaults by NewRouter.
type RouterDeps struct {
	LoadConfig          func() *config.Config
	NewLogger           func(cfg *config.Config, verbose bool) (*slog.Logger, func())
	IsTerminal          func(r io.Reader) bool
	VersionString       func() string
	InitTelemetry       func() func()
	CaptureError        func(err error, provider, stage string)
	CaptureSync         func(provider string, flags SyncFlags, meta telemetry.SyncMeta, result *sync.Result)
	CaptureCommand      func(command string, meta telemetry.CommandMeta)
	RunServe            func(cfg *config.Config, flags *ServeFlags) error
	RunCache            func(cfg *config.Config, args []string, out io.Writer) error
	RunUnmatched        func(cfg *config.Config, args []string, out io.Writer) error
	RunStatus           func(cfg *config.Config, flags StatusFlags, out io.Writer) error
	RunHistory          func(cfg *config.Config, flags HistoryFlags, out io.Writer) error
	RunDoctor           func(ctx context.Context, cfg *config.Config, flags DoctorFlags, logger *slog.Logger, out io.Writer) (doctor.Report, error)
	RunMultiSync        func(ctx context.Context, cfg *config.Config, flags MultiSyncFlags, logger *slog.Logger, out io.Writer) (*sync.MultiRunResult, error)
	RunLearn            func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, in io.Reader, out io.Writer) error
	RunUndo             func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, in io.Reader, out io.Writer) error
	RunOwners           func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, in io.Reader, out io.Writer) error
	RunInit             func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, in io.Reader, out, errOut io.Writer) (InitResult, error)
	RunAuth             func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, out, errOut io.Writer) error
	RunConnect          func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, in io.Reader, out, errOut io.Writer) error
	RunDisconnect       func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, out, errOut io.Writer) error
	RunTargetRefresh    func(ctx context.Context, cfg *config.Config, verbose bool, account string, out io.Writer) error
	RunTargetSetSession func(ctx context.Context, account string, in io.Reader, out io.Writer) error
	RunTargetOrders     func(ctx context.Context, cfg *config.Config, logger *slog.Logger, account string, flags SyncFlags, out io.Writer) error
	ListAmazonAccounts  func(cfg *config.Config) ([]string, error)
	ListCostcoAccounts  func() ([]string, bool, error)
	RunAmazonSetup      func(ctx context.Context, cfg *config.Config, opts AmazonImportOptions) error
	RunAmazonReturns    func(ctx context.Context, cfg *config.Config, logger *slog.Logger, account string, out io.Writer) error
	RunAmazonImport     func(ctx context.Context, cfg *config.Config, opts AmazonImportOptions) error
	RunProviderSync     func(ctx context.Context, cfg *config.Config, logger *slog.Logger, target targets.Target, flags SyncFlags, in io.Reader, out io.Writer) (*sync.Result, error)
}

// Router dispatches CLI arguments without mutating global state.
type Router struct {
	deps RouterDeps
}

// NewRouter creates a Router, filling any nil RouterDeps fields with defaults.
func NewRouter(deps RouterDeps) *Router {
	defaults := defaultRouterDeps()
	if deps.LoadConfig == nil {
		deps.LoadConfig = defaults.LoadConfig
	}
	if deps.NewLogger == nil {
		deps.NewLogger = defaults.NewLogger
	}
	if deps.IsTerminal == nil {
		deps.IsTerminal = defaults.IsTerminal
	}
	if deps.VersionString == nil {
		deps.VersionString = defaults.VersionString
	}
	if deps.InitTelemetry == nil {
		deps.InitTelemetry = defaults.InitTelemetry
	}
	if deps.CaptureError == nil {
		deps.CaptureError = defaults.CaptureError
	}
	if deps.CaptureSync == nil {
		deps.CaptureSync = defaults.CaptureSync
	}
	if deps.CaptureCommand == nil {
		deps.CaptureCommand = defaults.CaptureCommand
	}
	if deps.RunServe == nil {
		deps.RunServe = defaults.RunServe
	}
	if deps.RunCache == nil {
		deps.RunCache = defaults.RunCache
	}
	if deps.RunUnmatched == nil {
		deps.RunUnmatched = defaults.RunUnmatched
	}
	if deps.RunStatus == nil {
		deps.RunStatus = defaults.RunStatus
	}
	if deps.RunHistory == nil {
		deps.RunHistory = defaults.RunHistory
	}
	if deps.RunDoctor == nil {
		deps.RunDoctor = defaults.RunDoctor
	}
	if deps.RunMultiSync == nil {
		deps.RunMultiSync = defaults.RunMultiSync
	}
	if deps.RunLearn == nil {
		deps.RunLearn = defaults.RunLearn
	}
	if deps.RunUndo == nil {
		deps.RunUndo = defaults.RunUndo
	}
	if deps.RunOwners == nil {
		deps.RunOwners = defaults.RunOwners
	}
	if deps.RunInit == nil {
		deps.RunInit = defaults.RunInit
	}
	if deps.RunAuth == nil {
		deps.RunAuth = defaults.RunAuth
	}
	if deps.RunConnect == nil {
		deps.RunConnect = defaults.RunConnect
	}
	if deps.RunDisconnect == nil {
		deps.RunDisconnect = defaults.RunDisconnect
	}
	if deps.RunTargetRefresh == nil {
		deps.RunTargetRefresh = defaults.RunTargetRefresh
	}
	if deps.RunTargetSetSession == nil {
		deps.RunTargetSetSession = defaults.RunTargetSetSession
	}
	if deps.RunTargetOrders == nil {
		deps.RunTargetOrders = defaults.RunTargetOrders
	}
	if deps.ListAmazonAccounts == nil {
		deps.ListAmazonAccounts = defaults.ListAmazonAccounts
	}
	if deps.ListCostcoAccounts == nil {
		deps.ListCostcoAccounts = defaults.ListCostcoAccounts
	}
	if deps.RunAmazonSetup == nil {
		deps.RunAmazonSetup = defaults.RunAmazonSetup
	}
	if deps.RunAmazonReturns == nil {
		deps.RunAmazonReturns = defaults.RunAmazonReturns
	}
	if deps.RunAmazonImport == nil {
		deps.RunAmazonImport = defaults.RunAmazonImport
	}
	if deps.RunProviderSync == nil {
		deps.RunProviderSync = defaults.RunProviderSync
	}
	return &Router{deps: deps}
}

// Run executes the CLI entrypoint with explicit arguments and I/O streams.
// args should exclude the binary name (i.e., pass os.Args[1:]).
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return NewRouter(defaultRouterDeps()).Run(ctx, args, stdin, stdout, stderr)
}

// Run dispatches the CLI command in args and returns the process exit code.
func (r *Router) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	if len(args) == 0 {
		if err := PrintUsage(stdout); err != nil {
			return errorf(stderr, "could not write usage: %v", err)
		}
		return ExitCodeUsage
	}

	command, rest := args[0], args[1:]

	switch command {
	case "help", "-h", "-help", "--help":
		if err := PrintUsage(stdout); err != nil {
			return errorf(stderr, "could not write usage: %v", err)
		}
		return ExitCodeOK
	case "version", "-version", "--version":
		_, _ = fmt.Fprintln(stdout, r.deps.VersionString())
		return 0
	case "serve":
		flags, err := ParseServeFlags(rest, stderr)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		flush := r.deps.InitTelemetry()
		defer flush()
		r.deps.CaptureCommand("serve", telemetry.CommandMeta{})
		cfg := r.deps.LoadConfig()
		if err := r.deps.RunServe(cfg, flags); err != nil {
			r.deps.CaptureError(err, "serve", "serve")
			return errorf(stderr, "Server error: %v", err)
		}
		return 0
	case "cache":
		if len(rest) > 0 && (rest[0] == "-h" || rest[0] == "-help" || rest[0] == "--help" || rest[0] == "help") {
			if err := PrintUsage(stdout); err != nil {
				return errorf(stderr, "could not write usage: %v", err)
			}
			return ExitCodeOK
		}
		cfg := r.deps.LoadConfig()
		_, cleanup := r.deps.NewLogger(cfg, false)
		defer cleanup()

		if err := r.deps.RunCache(cfg, rest, stdout); err != nil {
			return errorf(stderr, "%v", err)
		}
		return 0
	case "unmatched":
		cfg := r.deps.LoadConfig()
		_, cleanup := r.deps.NewLogger(cfg, false)
		defer cleanup()

		if err := r.deps.RunUnmatched(cfg, rest, stdout); err != nil {
			code := ExitCodeError
			if isUsageError(err) {
				code = ExitCodeUsage
			}
			if jsonErrorEnabled(err, rest) {
				_ = writeJSON(stdout, CommandErrorJSONOutput{
					OK:        false,
					Command:   "unmatched",
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Error:     classifyCLIError(err, "", "", "", "unmatched"),
				})
				return code
			}
			return errorCodef(code, stderr, "%v", err)
		}
		return ExitCodeOK
	case "status":
		flags, err := ParseStatusFlags(rest, stderr)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitCodeOK
			}
			if flags.jsonHint {
				_ = writeJSON(stdout, CommandErrorJSONOutput{
					OK:        false,
					Command:   "status",
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Error:     classifyCLIError(err, "", "", "", "flags"),
				})
				return ExitCodeUsage
			}
			return errorCodef(ExitCodeUsage, stderr, "%v", err)
		}
		cfg := r.deps.LoadConfig()
		_, cleanup := r.deps.NewLogger(cfg, false)
		defer cleanup()

		if err := r.deps.RunStatus(cfg, flags, stdout); err != nil {
			if flags.JSON {
				_ = writeJSON(stdout, CommandErrorJSONOutput{
					OK:        false,
					Command:   "status",
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Error:     classifyCLIError(err, "", "", "", "status"),
				})
				return ExitCodeError
			}
			return errorf(stderr, "%v", err)
		}
		return ExitCodeOK
	case "history", "orders":
		flags, err := ParseHistoryFlags(rest, stderr)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitCodeOK
			}
			if flags.jsonHint {
				_ = writeJSON(stdout, CommandErrorJSONOutput{
					OK:        false,
					Command:   "history",
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Error:     classifyCLIError(err, "", "", "", "flags"),
				})
				return ExitCodeUsage
			}
			return errorCodef(ExitCodeUsage, stderr, "%v", err)
		}
		cfg := r.deps.LoadConfig()
		_, cleanup := r.deps.NewLogger(cfg, false)
		defer cleanup()

		if err := r.deps.RunHistory(cfg, flags, stdout); err != nil {
			if flags.JSON {
				_ = writeJSON(stdout, CommandErrorJSONOutput{
					OK:        false,
					Command:   "history",
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Error:     classifyCLIError(err, "", "", "", "history"),
				})
				return ExitCodeError
			}
			return errorf(stderr, "%v", err)
		}
		return ExitCodeOK
	case "doctor":
		var parseOutput bytes.Buffer
		flags, err := ParseDoctorFlags(rest, &parseOutput)
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.Copy(stderr, &parseOutput)
			return ExitCodeOK
		}
		if err == nil {
			_, err = targets.ParseFilter(flags.Providers, flags.Exclude, true)
		}
		if err != nil {
			if flags.jsonHint {
				_ = writeJSON(stdout, CommandErrorJSONOutput{OK: false, Command: "doctor", Timestamp: time.Now().UTC().Format(time.RFC3339), Error: classifyCLIError(asUsageError(err), "", "", "", "flags")})
				return ExitCodeUsage
			}
			_, _ = io.Copy(stderr, &parseOutput)
			return errorCodef(ExitCodeUsage, stderr, "%v", err)
		}
		if !flags.Offline {
			flush := r.deps.InitTelemetry()
			defer flush()
		}
		cfg := r.deps.LoadConfig()
		rootLogger, cleanup := r.deps.NewLogger(cfg, flags.Verbose)
		defer cleanup()

		report, err := r.deps.RunDoctor(ctx, cfg, flags, rootLogger, stdout)
		if err != nil {
			if !flags.Offline {
				r.deps.CaptureError(err, "doctor", "doctor")
			}
			return errorf(stderr, "%v", err)
		}
		if !flags.Offline {
			r.deps.CaptureCommand("doctor", telemetry.CommandMeta{
				Tags: map[string]string{
					"json": fmt.Sprintf("%t", flags.JSON),
				},
				Extras: map[string]any{
					"ok":      report.Summary.OK,
					"warn":    report.Summary.Warn,
					"failed":  report.Summary.Failed,
					"skipped": report.Summary.Skipped,
				},
			})
		}
		if report.HasFailures() {
			return 1
		}
		return 0
	case "sync":
		return r.runMultiSync(ctx, rest, stdin, stdout, stderr)
	case "learn":
		learnFlags, err := ParseLearnFlags(rest, stderr)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitCodeOK
			}
			if learnFlags.jsonHint {
				_ = writeJSON(stdout, buildLearnErrorJSONOutput(LearnFlags{JSON: true}, err, time.Now()))
				return ExitCodeUsage
			}
			return errorCodef(ExitCodeUsage, stderr, "%v", err)
		}
		emitTelemetry := learnFlags.DryRun || learnFlags.Yes || (!learnFlags.JSON && r.deps.IsTerminal(stdin))
		if emitTelemetry {
			flush := r.deps.InitTelemetry()
			defer flush()
		}
		cfg := r.deps.LoadConfig()
		rootLogger, cleanup := r.deps.NewLogger(cfg, learnFlags.Verbose)
		defer cleanup()

		if err := r.deps.RunLearn(ctx, cfg, rootLogger, rest, stdin, stdout); err != nil {
			if emitTelemetry {
				r.deps.CaptureError(err, "learn", "learn")
			}
			code := exitCodeForError(err, "")
			if isUsageError(err) {
				code = ExitCodeUsage
			}
			if learnFlags.JSON {
				_ = writeJSON(stdout, buildLearnErrorJSONOutput(learnFlags, err, time.Now()))
				return code
			}
			if sync.IsMonarchAuthError(err) {
				FprintSyncError(stderr, "", "", "", "", err)
				return ExitCodeAuth
			}
			return errorCodef(code, stderr, "%v", err)
		}
		if emitTelemetry {
			r.deps.CaptureCommand("learn", telemetry.CommandMeta{
				Tags: learnTelemetryTags(learnFlags),
			})
		}
		return ExitCodeOK
	case "undo":
		cfg := r.deps.LoadConfig()
		rootLogger, cleanup := r.deps.NewLogger(cfg, HasVerboseFlag(rest))
		defer cleanup()

		if err := r.deps.RunUndo(ctx, cfg, rootLogger, rest, stdin, stdout); err != nil {
			if sync.IsMonarchAuthError(err) {
				FprintSyncError(stderr, "", "", "", "", err)
				return ExitCodeAuth
			}
			code := ExitCodeError
			if isUsageError(err) {
				code = ExitCodeUsage
			}
			return errorCodef(code, stderr, "%v", err)
		}
		return ExitCodeOK
	case "owners":
		cfg := r.deps.LoadConfig()
		rootLogger, cleanup := r.deps.NewLogger(cfg, HasVerboseFlag(rest))
		defer cleanup()

		if err := r.deps.RunOwners(ctx, cfg, rootLogger, rest, stdin, stdout); err != nil {
			if sync.IsMonarchAuthError(err) {
				FprintSyncError(stderr, "", "", "", "", err)
				return ExitCodeAuth
			}
			code := ExitCodeError
			if isUsageError(err) {
				code = ExitCodeUsage
			}
			return errorCodef(code, stderr, "%v", err)
		}
		return ExitCodeOK
	case "init":
		if _, err := ParseInitFlags(rest, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitCodeOK
			}
			return errorCodef(ExitCodeUsage, stderr, "%v", err)
		}
		if !r.deps.IsTerminal(stdin) {
			return errorf(stderr, "%s", initNotTerminalMsg)
		}
		flush := r.deps.InitTelemetry()
		defer flush()

		cfg := r.deps.LoadConfig()
		rootLogger, cleanup := r.deps.NewLogger(cfg, false)
		defer cleanup()

		res, err := r.deps.RunInit(ctx, cfg, rootLogger, rest, stdin, stdout, stderr)
		r.deps.CaptureCommand("init", telemetry.CommandMeta{
			Tags: initTelemetryTags(res, err),
		})
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitCodeOK
			}
			code := ExitCodeError
			if isUsageError(err) {
				code = ExitCodeUsage
			}
			return errorCodef(code, stderr, "%v", err)
		}
		return ExitCodeOK
	case "auth":
		cfg := r.deps.LoadConfig()
		rootLogger, cleanup := r.deps.NewLogger(cfg, false)
		defer cleanup()

		if err := r.deps.RunAuth(ctx, cfg, rootLogger, rest, stdout, stderr); err != nil {
			if isAuthHelpError(err) {
				return ExitCodeOK
			}
			code := ExitCodeError
			if isUsageError(err) {
				code = ExitCodeUsage
			}
			if jsonErrorEnabled(err, rest) {
				_ = writeJSON(stdout, CommandErrorJSONOutput{
					OK:        false,
					Command:   "auth",
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Error:     classifyCLIError(err, "", "", "", "auth"),
				})
				return code
			}
			return errorCodef(code, stderr, "%v", err)
		}
		return ExitCodeOK
	case "connect":
		cfg := r.deps.LoadConfig()
		rootLogger, cleanup := r.deps.NewLogger(cfg, false)
		defer cleanup()

		if err := r.deps.RunConnect(ctx, cfg, rootLogger, rest, stdin, stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitCodeOK
			}
			code := ExitCodeError
			if isUsageError(err) {
				code = ExitCodeUsage
			}
			if jsonErrorEnabled(err, rest) {
				_ = writeJSON(stdout, CommandErrorJSONOutput{
					OK:        false,
					Command:   "connect",
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Error:     classifyCLIError(err, "", "", "", "connect"),
				})
				return code
			}
			if errors.Is(err, context.Canceled) && r.deps.IsTerminal(stdin) {
				_, _ = fmt.Fprintln(stderr, "Canceled.")
				return ExitCodeOK
			}
			return errorCodef(code, stderr, "%v", err)
		}
		return ExitCodeOK
	case "disconnect":
		cfg := r.deps.LoadConfig()
		rootLogger, cleanup := r.deps.NewLogger(cfg, false)
		defer cleanup()

		if err := r.deps.RunDisconnect(ctx, cfg, rootLogger, rest, stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return ExitCodeOK
			}
			code := ExitCodeError
			if isUsageError(err) {
				code = ExitCodeUsage
			}
			if jsonErrorEnabled(err, rest) {
				_ = writeJSON(stdout, CommandErrorJSONOutput{
					OK:        false,
					Command:   "disconnect",
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Error:     classifyCLIError(err, "", "", "", "disconnect"),
				})
				return code
			}
			return errorCodef(code, stderr, "%v", err)
		}
		return ExitCodeOK
	case "costco", "walmart", "amazon", "target", "homedepot":
		return r.runProvider(ctx, command, rest, stdin, stdout, stderr)
	default:
		if _, err := fmt.Fprintf(stdout, "Unknown provider: %s\n", command); err != nil {
			return errorf(stderr, "could not write usage: %v", err)
		}
		if err := PrintUsage(stdout); err != nil {
			return errorf(stderr, "could not write usage: %v", err)
		}
		return ExitCodeUsage
	}
}

func (r *Router) runMultiSync(ctx context.Context, rest []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags, err := ParseMultiSyncFlags(rest, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitCodeOK
		}
		if flags.jsonHint {
			_ = writeJSON(stdout, buildMultiSyncErrorJSONOutput(MultiSyncFlags{JSON: true}, "", err, time.Now()))
			return ExitCodeUsage
		}
		return errorCodef(ExitCodeUsage, stderr, "%v", err)
	}
	if err := ValidateReviewFlags(SyncFlags{Interactive: flags.Interactive, ReviewLow: flags.ReviewLow, DryRun: flags.DryRun, JSON: flags.JSON}, r.deps.IsTerminal(stdin)); err != nil {
		code := ExitCodeError
		if isUsageError(err) {
			code = ExitCodeUsage
		}
		if flags.JSON {
			_ = writeJSON(stdout, buildMultiSyncErrorJSONOutput(flags, "", err, time.Now()))
			return code
		}
		return errorCodef(code, stderr, "%v", err)
	}
	if _, err := targets.ParseFilter(flags.Providers, flags.Exclude, false); err != nil {
		if flags.JSON {
			_ = writeJSON(stdout, buildMultiSyncErrorJSONOutput(flags, "", err, time.Now()))
			return ExitCodeUsage
		}
		return errorCodef(ExitCodeUsage, stderr, "%v", err)
	}

	flush := r.deps.InitTelemetry()
	defer flush()

	cfg := r.deps.LoadConfig()
	rootLogger, cleanup := r.deps.NewLogger(cfg, flags.Verbose)
	defer cleanup()

	multiRes, err := r.deps.RunMultiSync(ctx, cfg, flags, rootLogger, stdout)
	if err != nil {
		r.deps.CaptureError(unwrapStagedError(err), "sync", errorStage(err, "sync"))
		var jwe *jsonWrittenError
		if errors.As(err, &jwe) {
			if multiRes != nil {
				r.captureMultiSyncTelemetry(cfg, flags, multiRes)
			}
			return jwe.exitCode
		}
		if flags.JSON {
			_ = writeJSON(stdout, buildMultiSyncErrorJSONOutput(flags, cfg.Providers.Amazon.CookieFile, err, time.Now()))
			return exitCodeForError(err, "")
		}
		FprintSyncError(stderr, "", "", "", cfg.Providers.Amazon.CookieFile, err)
		return exitCodeForError(err, "")
	}
	if multiRes == nil {
		return ExitCodeOK
	}

	r.captureMultiSyncTelemetry(cfg, flags, multiRes)

	if multiRes.Quit && !flags.JSON {
		_, _ = fmt.Fprintln(stdout, "Review ended early; remaining targets/orders were not processed.")
	}
	return exitCodeForMultiSync(multiRes)
}

func (r *Router) captureMultiSyncTelemetry(cfg *config.Config, flags MultiSyncFlags, multiRes *sync.MultiRunResult) {
	for _, tr := range multiRes.Targets {
		if tr.Err != nil {
			r.deps.CaptureError(tr.Err, tr.Target.Provider, "sync")
			continue
		}
		if tr.Result != nil {
			targetFlags := SyncFlags{
				DryRun:       flags.DryRun,
				LookbackDays: tr.Target.LookbackDays,
				MaxOrders:    tr.Target.MaxOrders,
				Force:        flags.Force,
				Verbose:      flags.Verbose,
				NoCache:      flags.NoCache,
				Interactive:  flags.Interactive,
				ReviewLow:    flags.ReviewLow,
				Account:      tr.Target.Account,
			}
			meta := buildSyncTelemetryMeta(cfg, "sync", tr.Target.Provider, tr.Target.OwnerAccount(), tr.Target.DistinctLegacy, targetFlags)
			r.deps.CaptureSync(tr.Target.Provider, targetFlags, meta, tr.Result)
		}
	}
}

func (r *Router) runProvider(ctx context.Context, providerName string, rest []string, stdin io.Reader, stdout, stderr io.Writer) int {
	amazonSetup := providerName == "amazon" && len(rest) > 0 && rest[0] == "setup"
	amazonReturns := providerName == "amazon" && len(rest) > 0 && rest[0] == "returns"
	targetSubcommand := ""
	if providerName == "target" && len(rest) > 0 && (rest[0] == "set-session" || rest[0] == "orders" || rest[0] == "refresh") {
		targetSubcommand = rest[0]
	}

	var flagArgs []string
	switch {
	case amazonSetup || amazonReturns || targetSubcommand != "":
		flagArgs = rest[1:]
	case providerName == "amazon" && len(rest) > 0 && !strings.HasPrefix(rest[0], "-"):
		// Place positional account after flags so flag.FlagSet parses all flags
		// without masking -account conflicts or -list-accounts extra-arg checks.
		flagArgs = make([]string, 0, len(rest))
		flagArgs = append(flagArgs, rest[1:]...)
		flagArgs = append(flagArgs, rest[0])
	default:
		flagArgs = rest
	}

	flags, err := ParseSyncFlags(providerName, flagArgs, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitCodeOK
		}
		if flags.jsonHint {
			_ = writeJSON(stdout, buildProviderSyncErrorJSONOutput(providerName, "", "", SyncFlags{JSON: true}, "", err, time.Now()))
		}
		return ExitCodeUsage
	}

	failProvider := func(code int, account, owner, cookieFile string, err error) int {
		if flags.JSON {
			_ = writeJSON(stdout, buildProviderSyncErrorJSONOutput(providerName, account, owner, flags, cookieFile, err, time.Now()))
			return code
		}
		return errorf(stderr, "%v", err)
	}
	failProviderMsg := func(code int, owner, cookieFile, format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		if flags.JSON {
			_ = writeJSON(stdout, buildProviderSyncErrorJSONOutput(providerName, "", owner, flags, cookieFile, errors.New(msg), time.Now()))
			return code
		}
		return errorCodef(code, stderr, "%s", msg)
	}

	if err := ValidateReviewFlags(flags, r.deps.IsTerminal(stdin)); err != nil {
		code := ExitCodeError
		if isUsageError(err) {
			code = ExitCodeUsage
		}
		return failProvider(code, "", "", "", err)
	}

	if flags.CookieFileSet && providerName != "amazon" && providerName != "homedepot" {
		return failProviderMsg(ExitCodeUsage, "", "", "-cookie-file is only supported for the amazon and homedepot providers")
	}
	if providerName == "walmart" && strings.TrimSpace(flags.OrderID) != "" {
		return failProviderMsg(ExitCodeUsage, "", "", "-order-id is not supported for the walmart provider")
	}
	cfg := r.deps.LoadConfig()
	if flags.CookieFile != "" && providerName == "homedepot" {
		cfg.Providers.HomeDepot.CookieFile = flags.CookieFile
	} else if flags.CookieFile != "" && providerName == "amazon" {
		cfg.Providers.Amazon.CookieFile = flags.CookieFile
	}
	rootLogger, cleanup := r.deps.NewLogger(cfg, flags.Verbose)
	defer cleanup()

	if providerName != "amazon" && len(flags.ExtraArgs) > 0 {
		return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "Unexpected positional arguments are only supported for the amazon provider")
	}

	amazonAccount := ""
	if providerName == "amazon" {
		if amazonSetup {
			amazonAccount, err = ResolveAmazonSetupAccount(flags.Account, flags.ExtraArgs)
		} else {
			amazonAccount, err = ResolveAmazonAccount(cfg, flags.Account, flags.ExtraArgs)
		}
		if err != nil {
			return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "Invalid Amazon account arguments: %v", err)
		}
		if err := targets.ValidateAccountName(providerName, amazonAccount); err != nil {
			return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "%s", err.Error())
		}
	}

	targetAccount := ""
	if providerName == "target" {
		targetAccount = config.ResolveDefaultAccount(cfg, targets.ProviderTarget, flags.Account)
		if err := targets.ValidateAccountName(providerName, targetAccount); err != nil {
			return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "%s", err.Error())
		}
	}

	costcoAccount := ""
	if providerName == "costco" {
		costcoAccount = config.ResolveDefaultAccount(cfg, targets.ProviderCostco, flags.Account)
		if err := targets.ValidateAccountName(providerName, costcoAccount); err != nil {
			return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "%s", err.Error())
		}
	}

	if !targets.SupportsAccounts(providerName) && flags.Account != "" {
		return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "-account is only supported for the amazon, target, and costco providers")
	}

	switch targetSubcommand {
	case "refresh":
		if err := r.deps.RunTargetRefresh(ctx, cfg, flags.Verbose, targetAccount, stdout); err != nil {
			return errorf(stderr, "Target login for %s: %v", targetAccount, err)
		}
		return ExitCodeOK
	case "set-session":
		if err := r.deps.RunTargetSetSession(ctx, targetAccount, stdin, stdout); err != nil {
			return errorf(stderr, "Target session for %s: %v", targetAccount, err)
		}
		return ExitCodeOK
	case "orders":
		if err := r.deps.RunTargetOrders(ctx, cfg, rootLogger, targetAccount, flags, stdout); err != nil {
			return errorf(stderr, "%v", err)
		}
		return ExitCodeOK
	}

	if flags.ListAccounts {
		if providerName != "amazon" && providerName != "costco" {
			if flags.JSON {
				return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "-list-accounts is only supported for the amazon and costco providers")
			}
			_, _ = fmt.Fprintln(stdout, "-list-accounts is only supported for the amazon and costco providers")
			return ExitCodeUsage
		}
		if len(flags.ExtraArgs) > 0 {
			return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "-list-accounts does not accept account arguments; use -account when syncing")
		}
		var (
			accounts        []string
			hasNamedDefault bool
			err             error
			emptyHint       string
			usageHint       string
		)
		switch providerName {
		case "costco":
			accounts, hasNamedDefault, err = r.deps.ListCostcoAccounts()
			emptyHint = "Run 'itemize connect costco' (or 'itemize connect costco -account <name>') to add one."
			usageHint = "Use with: itemize costco -account <name> (or 'itemize costco' for the default account)"
		case "amazon":
			accounts, err = r.deps.ListAmazonAccounts(cfg)
			emptyHint = "Run 'itemize amazon setup -account <name>' to create one."
			usageHint = "Use with: itemize amazon -account <name>"
		}
		if err != nil {
			return failProviderMsg(ExitCodeError, "", targets.FixCookieFile(cfg, providerName), "Failed to list %s accounts: %v", targets.ProviderTitle(providerName), err)
		}
		if err := renderListAccounts(stdout, cfg, providerName, accounts, hasNamedDefault, flags.JSON, emptyHint, usageHint); err != nil {
			return failProvider(ExitCodeError, "", "", targets.FixCookieFile(cfg, providerName), err)
		}
		return ExitCodeOK
	}

	if amazonSetup {
		if flags.ImportBrowserProfile != "" {
			return errorf(stderr, "amazon setup creates its own browser profile; omit -import-browser-profile")
		}
		if err := r.deps.RunAmazonSetup(ctx, cfg, AmazonImportOptions{
			Account:        amazonAccount,
			CookieFile:     flags.CookieFile,
			PlaywrightRoot: flags.PlaywrightRoot,
			Headless:       flags.Headless,
			SkipAuthCheck:  flags.SkipAuthCheck,
			Out:            stdout,
			ErrOut:         stderr,
		}); err != nil {
			if errors.Is(err, context.Canceled) && r.deps.IsTerminal(stdin) {
				_, _ = fmt.Fprintln(stderr, "Canceled.")
				return ExitCodeOK
			}
			return errorf(stderr, "Amazon setup failed: %v", err)
		}
		return ExitCodeOK
	}

	if amazonReturns {
		if err := r.deps.RunAmazonReturns(ctx, cfg, rootLogger, amazonAccount, stdout); err != nil {
			return errorf(stderr, "%v", err)
		}
		return ExitCodeOK
	}

	if flags.ImportBrowserProfile != "" {
		if providerName != "amazon" {
			if flags.JSON {
				return failProvider(ExitCodeUsage, "", "", targets.FixCookieFile(cfg, providerName), errors.New("-import-browser-profile is only supported for the amazon provider"))
			}
			_, _ = fmt.Fprintln(stdout, "-import-browser-profile is only supported for the amazon provider")
			return ExitCodeUsage
		}
		importCookieFile := flags.CookieFile
		if importCookieFile == "" && amazonAccount == "" {
			importCookieFile = cfg.Providers.Amazon.CookieFile
		}
		if err := r.deps.RunAmazonImport(ctx, cfg, AmazonImportOptions{
			ProfileDir:     flags.ImportBrowserProfile,
			Account:        amazonAccount,
			CookieFile:     importCookieFile,
			PlaywrightRoot: flags.PlaywrightRoot,
			Headless:       flags.Headless,
			SkipAuthCheck:  flags.SkipAuthCheck,
			Out:            stdout,
			ErrOut:         stderr,
		}); err != nil {
			if errors.Is(err, context.Canceled) && r.deps.IsTerminal(stdin) {
				_, _ = fmt.Fprintln(stderr, "Canceled.")
				return ExitCodeOK
			}
			// Auth import failures can include local browser profile paths.
			// Keep them on the user's terminal instead of sending telemetry.
			return errorf(stderr, "Amazon authentication failed: %v", err)
		}
		return ExitCodeOK
	}

	rawAccount := ""
	switch providerName {
	case "amazon":
		rawAccount = amazonAccount
	case "target":
		rawAccount = targetAccount
	case "costco":
		rawAccount = costcoAccount
	}

	var singleDisc targets.Discovery
	if providerName == targets.ProviderCostco && (rawAccount == "" || rawAccount == "default") {
		costcoAccounts, hasNamedDefault, discErr := r.deps.ListCostcoAccounts()
		if discErr != nil {
			return failProviderMsg(ExitCodeError, "", targets.FixCookieFile(cfg, providerName), "Failed to discover Costco accounts: %v", discErr)
		}
		singleDisc.CostcoAccounts = costcoAccounts
		singleDisc.CostcoHasNamedDefault = hasNamedDefault
	}
	singleTarget, targetErr := targets.ResolveSingleTarget(cfg, singleDisc, providerName, rawAccount)
	if targetErr != nil {
		return failProviderMsg(ExitCodeUsage, "", targets.FixCookieFile(cfg, providerName), "%s", targetErr.Error())
	}

	flush := r.deps.InitTelemetry()
	defer flush()

	result, err := r.deps.RunProviderSync(ctx, cfg, rootLogger, singleTarget, flags, stdin, stdout)
	if err != nil {
		r.deps.CaptureError(unwrapStagedError(err), singleTarget.Provider, errorStage(err, "sync"))
		var jwe *jsonWrittenError
		if errors.As(err, &jwe) {
			if result != nil {
				meta := buildSyncTelemetryMeta(cfg, "single", singleTarget.Provider, singleTarget.OwnerAccount(), singleTarget.DistinctLegacy, flags)
				r.deps.CaptureSync(singleTarget.Provider, flags, meta, result)
			}
			return jwe.exitCode
		}
		if flags.JSON {
			_ = writeJSON(stdout, buildProviderSyncErrorJSONOutput(singleTarget.Provider, singleTarget.Account, cfg.ResolveTargetOwner(singleTarget.Provider, singleTarget.OwnerAccount(), singleTarget.DistinctLegacy), flags, targets.FixCookieFile(cfg, singleTarget.Provider), err, time.Now()))
			return exitCodeForError(err, singleTarget.Provider)
		}
		FprintSyncError(stderr, "", singleTarget.Provider, singleTarget.Account, targets.FixCookieFile(cfg, singleTarget.Provider), err)
		return exitCodeForError(err, singleTarget.Provider)
	}

	if result != nil {
		if result.Quit && !flags.JSON {
			_, _ = fmt.Fprintln(stdout, "Review ended early; remaining orders were not processed.")
		}
		meta := buildSyncTelemetryMeta(cfg, "single", singleTarget.Provider, singleTarget.OwnerAccount(), singleTarget.DistinctLegacy, flags)
		r.deps.CaptureSync(singleTarget.Provider, flags, meta, result)
	}
	return exitCodeForProviderSync(result, singleTarget.Provider)
}

type stagedError struct {
	stage string
	err   error
}

func (e *stagedError) Error() string {
	return e.err.Error()
}

func (e *stagedError) Unwrap() error {
	return e.err
}

func errorStage(err error, fallback string) string {
	var se *stagedError
	if errors.As(err, &se) && se.stage != "" {
		return se.stage
	}
	return fallback
}

func unwrapStagedError(err error) error {
	var se *stagedError
	if errors.As(err, &se) {
		return se.err
	}
	return err
}

func errorCodef(code int, stderr io.Writer, format string, args ...any) int {
	_, _ = fmt.Fprintf(stderr, "Error: "+format+"\n", args...)
	return code
}

func errorf(stderr io.Writer, format string, args ...any) int {
	return errorCodef(ExitCodeError, stderr, format, args...)
}

func renderListAccounts(
	out io.Writer,
	cfg *config.Config,
	providerName string,
	accounts []string,
	hasNamedDefault bool,
	jsonMode bool,
	emptyHint, usageHint string,
) error {
	hasLegacy := false
	for _, acct := range accounts {
		switch acct {
		case "":
			hasLegacy = true
		case "default":
			hasNamedDefault = true
		}
	}
	hasDuplicateDefault := hasLegacy && hasNamedDefault
	title := targets.ProviderTitle(providerName)

	if jsonMode {
		items := make([]ProviderAccountJSON, 0, len(accounts))
		for _, acct := range accounts {
			t := targets.Target{
				Provider:       providerName,
				Account:        acct,
				DistinctLegacy: acct == "" && hasDuplicateDefault,
			}
			items = append(items, ProviderAccountJSON{
				Account: t.DisplayAccount(),
				Legacy:  providerName == targets.ProviderCostco && acct == "",
				Owner:   cfg.ResolveTargetOwner(providerName, t.OwnerAccount(), t.DistinctLegacy),
			})
		}
		return writeJSON(out, ProviderListAccountsJSONOutput{
			OK:       true,
			Command:  providerName,
			Action:   "list_accounts",
			Accounts: items,
		})
	}

	if len(accounts) == 0 {
		_, _ = fmt.Fprintf(out, "No saved %s accounts found.\n", title)
		_, _ = fmt.Fprintln(out, emptyHint)
		return nil
	}
	_, _ = fmt.Fprintf(out, "Saved %s accounts:\n", title)
	for _, acct := range accounts {
		t := targets.Target{
			Provider:       providerName,
			Account:        acct,
			DistinctLegacy: acct == "" && hasDuplicateDefault,
		}
		label := acct
		if providerName == targets.ProviderCostco && acct == "" {
			label = "default (legacy ~/.costco)"
		}
		if owner := cfg.ResolveTargetOwner(providerName, t.OwnerAccount(), t.DistinctLegacy); owner != "" {
			_, _ = fmt.Fprintf(out, "  %s  (owner: %s)\n", label, owner)
		} else {
			_, _ = fmt.Fprintf(out, "  %s\n", label)
		}
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, usageHint)
	return nil
}

func buildSyncTelemetryMeta(cfg *config.Config, invocation, provider, account string, distinctLegacy bool, flags SyncFlags) telemetry.SyncMeta {
	llmProvider := "unknown"
	cacheEnabled := !flags.NoCache
	hasRules := false
	hasSyncTag := false
	hasOwner := false
	if cfg != nil {
		if backend, _, _, err := clients.SelectBackend(cfg, nil); err == nil && backend != nil {
			if p := backend.Info().Provider; p != "" {
				llmProvider = p
			}
		}
		cacheEnabled = cfg.Categorizer.IsCacheEnabled() && !flags.NoCache
		hasRules = len(cfg.Categorizer.Rules) > 0
		hasSyncTag = strings.TrimSpace(cfg.GetAPIKey(cfg.Monarch.SyncTag, "MONARCH_SYNC_TAG")) != ""
		hasOwner = cfg.ResolveTargetOwner(provider, account, distinctLegacy) != ""
	}
	return telemetry.SyncMeta{
		Invocation:   invocation,
		LLMProvider:  llmProvider,
		Interactive:  flags.Interactive || flags.ReviewLow,
		ReviewLow:    flags.ReviewLow,
		CacheEnabled: cacheEnabled,
		HasRules:     hasRules,
		HasSyncTag:   hasSyncTag,
		HasOwner:     hasOwner,
	}
}

func learnTelemetryTags(flags LearnFlags) map[string]string {
	tags := map[string]string{
		"dry_run":       fmt.Sprintf("%t", flags.DryRun),
		"yes":           fmt.Sprintf("%t", flags.Yes),
		"include_multi": fmt.Sprintf("%t", flags.IncludeMultiItem),
		"json":          fmt.Sprintf("%t", flags.JSON),
	}
	switch p := strings.ToLower(strings.TrimSpace(flags.Provider)); p {
	case "walmart", "costco", "amazon", "target", "homedepot":
		tags["provider"] = p
	}
	return tags
}

func initTelemetryTags(res InitResult, err error) map[string]string {
	outcome := res.Outcome
	switch outcome {
	case InitOutcomeConfigured, InitOutcomeCanceled, InitOutcomeFailed:
	default:
		if err != nil {
			outcome = InitOutcomeFailed
		} else {
			outcome = InitOutcomeCanceled
		}
	}
	tags := map[string]string{
		"outcome": outcome,
	}
	switch p := strings.ToLower(strings.TrimSpace(res.Provider)); p {
	case credentials.ProviderOllama,
		credentials.ProviderLMStudio,
		credentials.ProviderChatGPT,
		credentials.ProviderOpenRouter,
		credentials.ProviderAnthropic,
		credentials.ProviderOpenAI,
		credentials.ProviderGemini:
		tags["provider"] = p
	}
	return tags
}

func defaultRouterDeps() RouterDeps {
	return RouterDeps{
		LoadConfig: config.LoadOrEnv,
		NewLogger: func(cfg *config.Config, verbose bool) (*slog.Logger, func()) {
			rootLogger := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
			slog.SetDefault(rootLogger)
			return rootLogger, logging.CloseLogFile
		},
		IsTerminal:    isReaderTerminal,
		VersionString: version.String,
		InitTelemetry: telemetry.Init,
		CaptureError:  telemetry.CaptureError,
		CaptureSync: func(provider string, flags SyncFlags, meta telemetry.SyncMeta, result *sync.Result) {
			telemetry.CaptureSyncWithMeta(provider, flags.ToSyncOptions(), result, meta)
		},
		CaptureCommand:      telemetry.CaptureCommand,
		RunServe:            RunServe,
		RunCache:            defaultRunCache,
		RunUnmatched:        defaultRunUnmatched,
		RunStatus:           defaultRunStatus,
		RunHistory:          defaultRunHistory,
		RunDoctor:           RunDoctorCommand,
		RunMultiSync:        defaultRunMultiSync,
		RunLearn:            RunLearnWithConfig,
		RunUndo:             RunUndoWithConfig,
		RunOwners:           RunOwnersWithConfig,
		RunInit:             RunInitWithConfig,
		RunAuth:             RunAuthWithConfig,
		RunConnect:          RunConnectWithConfig,
		RunDisconnect:       RunDisconnectWithConfig,
		RunTargetRefresh:    RunTargetRefresh,
		RunTargetSetSession: RunTargetSetSession,
		RunTargetOrders:     defaultRunTargetOrders,
		ListAmazonAccounts:  ListAmazonAccounts,
		ListCostcoAccounts:  connectadapter.DiscoverCostcoState,
		RunAmazonSetup:      RunAmazonSetup,
		RunAmazonReturns:    defaultRunAmazonReturns,
		RunAmazonImport:     RunAmazonBrowserProfileImport,
		RunProviderSync:     defaultRunProviderSync,
	}
}

func defaultRunCache(cfg *config.Config, args []string, out io.Writer) error {
	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}
	defer func() { _ = store.Close() }()

	var existingRules []config.CategorizationRule
	if cfg != nil {
		existingRules = cfg.Categorizer.Rules
	}
	return RunCacheCommandWithOptions(store, CacheCommandOptions{
		ExistingRules:   existingRules,
		ReviewThreshold: appcache.ResolveReviewThreshold(cfg),
	}, args, out)
}

func defaultRunUnmatched(cfg *config.Config, args []string, out io.Writer) error {
	return runUnmatchedWithOpener(func() (storage.UnmatchedOrderRepository, func(), error) {
		store, err := storage.NewStorage(cfg.Storage.DatabasePath)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to initialize storage: %w", err)
		}
		return store, func() { _ = store.Close() }, nil
	}, args, out, time.Now())
}

func defaultRunStatus(cfg *config.Config, flags StatusFlags, out io.Writer) error {
	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}
	defer func() { _ = store.Close() }()

	return RunStatusCommand(store, flags, out)
}

func defaultRunHistory(cfg *config.Config, flags HistoryFlags, out io.Writer) error {
	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}
	defer func() { _ = store.Close() }()

	return RunHistoryCommand(store, flags, out)
}

func initSyncRuntime(
	cfg *config.Config,
	rootLogger *slog.Logger,
	dryRun, noCache bool,
	lockOp string,
) (*storage.Storage, *clients.Clients, *slog.Logger, func(), error) {
	var lock *procguard.Guard
	if !dryRun {
		var err error
		lock, err = procguard.TryAcquire(cfg.Storage.DatabasePath, lockOp)
		if err != nil {
			return nil, nil, nil, nil, &stagedError{stage: "lock", err: err}
		}
	}

	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		if lock != nil {
			lock.Release()
		}
		return nil, nil, nil, nil, &stagedError{stage: "init", err: fmt.Errorf("failed to initialize storage: %w", err)}
	}

	syncLogger := logging.WithSystem(rootLogger, "sync")
	var catCache categorizer.Cache
	if cfg.Categorizer.IsCacheEnabled() && !noCache {
		catCache = clients.NewStorageCache(store, syncLogger)
	}
	serviceClients, err := clients.NewClientsWithOptions(cfg, clients.ClientOptions{
		Cache:  catCache,
		Logger: rootLogger,
	})
	if err != nil {
		_ = store.Close()
		if lock != nil {
			lock.Release()
		}
		return nil, nil, nil, nil, &stagedError{stage: "init", err: fmt.Errorf("failed to initialize clients: %w", err)}
	}

	cleanup := func() {
		_ = store.Close()
		if lock != nil {
			lock.Release()
		}
	}
	return store, serviceClients, syncLogger, cleanup, nil
}

func defaultRunMultiSync(
	ctx context.Context,
	cfg *config.Config,
	flags MultiSyncFlags,
	rootLogger *slog.Logger,
	out io.Writer,
) (*sync.MultiRunResult, error) {
	store, serviceClients, _, cleanup, err := initSyncRuntime(cfg, rootLogger, flags.DryRun, flags.NoCache, "sync")
	if err != nil {
		return nil, err
	}
	defer cleanup()

	return RunMultiSyncCommand(ctx, cfg, flags, serviceClients, store, rootLogger, out)
}

func defaultRunTargetOrders(
	ctx context.Context,
	cfg *config.Config,
	rootLogger *slog.Logger,
	account string,
	flags SyncFlags,
	out io.Writer,
) error {
	provider, err := NewTargetProviderWithLogger(cfg, rootLogger, account)
	if err != nil {
		return fmt.Errorf("failed to create Target provider: %w", err)
	}
	var orders []providers.Order
	var fetchErr error
	if flags.OrderID != "" {
		orders, fetchErr = provider.FetchOrder(ctx, flags.OrderID)
	} else {
		end := time.Now()
		var fetched providers.FetchResult
		fetched, fetchErr = provider.FetchOrders(ctx, providers.FetchOptions{
			StartDate:      end.AddDate(0, 0, -flags.LookbackDays),
			EndDate:        end,
			MaxOrders:      flags.MaxOrders,
			IncludeDetails: true,
		})
		orders = fetched.Orders
	}
	if fetchErr != nil {
		return fmt.Errorf("failed to fetch Target orders: %w", fetchErr)
	}
	if err := PrintTargetOrders(out, orders); err != nil {
		return fmt.Errorf("failed to print Target orders: %w", err)
	}
	return nil
}

func defaultRunAmazonReturns(
	ctx context.Context,
	cfg *config.Config,
	rootLogger *slog.Logger,
	account string,
	out io.Writer,
) error {
	provider, err := NewAmazonProviderWithLogger(cfg, rootLogger, account)
	if err != nil {
		return fmt.Errorf("failed to create Amazon provider: %w", err)
	}
	returns, err := provider.FetchReturns(ctx)
	if err != nil {
		return fmt.Errorf("failed to fetch Amazon returns: %w", err)
	}
	if err := PrintAmazonReturns(out, returns); err != nil {
		return fmt.Errorf("failed to print Amazon returns: %w", err)
	}
	return nil
}

func defaultRunProviderSync(
	ctx context.Context,
	cfg *config.Config,
	rootLogger *slog.Logger,
	target targets.Target,
	flags SyncFlags,
	in io.Reader,
	out io.Writer,
) (*sync.Result, error) {
	providerName := target.Provider
	account := target.Account
	op := providerName
	if account != "" {
		op += ":" + account
	}
	store, serviceClients, syncLogger, cleanup, err := initSyncRuntime(cfg, rootLogger, flags.DryRun, flags.NoCache, op)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	var provider providers.OrderProvider
	switch providerName {
	case "costco":
		provider, err = NewCostcoProviderWithLogger(cfg, rootLogger, account)
	case "walmart":
		provider, err = NewWalmartProviderWithLogger(cfg, rootLogger)
	case "amazon":
		provider, err = NewAmazonProviderWithLogger(cfg, rootLogger, account)
	case "target":
		account = config.ResolveDefaultAccount(cfg, targets.ProviderTarget, account)
		target.Account = account
		provider, err = NewTargetProviderWithContext(ctx, cfg, rootLogger, account)
	case "homedepot":
		provider, err = NewHomeDepotProviderWithLogger(cfg, rootLogger)
	default:
		return nil, &stagedError{stage: "provider_create", err: fmt.Errorf("unknown provider: %s", providerName)}
	}
	if err != nil {
		return nil, &stagedError{stage: "provider_create", err: fmt.Errorf("failed to create provider: %w", err)}
	}

	resolvedAccount := target.DisplayAccount()
	configuredOwner := cfg.ResolveTargetOwner(providerName, target.OwnerAccount(), target.DistinctLegacy)
	started := time.Now()
	if !flags.JSON {
		FprintStartupBannerWithOwner(
			out,
			provider.DisplayName(),
			flags.DryRun,
			flags.LookbackDays,
			flags.MaxOrders,
			flags.Force,
			flags.NoCache,
			resolvedAccount,
			flags.OrderID,
			configuredOwner,
		)
	}

	opts := flags.ToSyncOptions()
	opts.Owner = configuredOwner
	opts.Account = account
	if !flags.JSON {
		opts.FetchCallback = func(summary sync.FetchSummary) {
			FprintFetchSummary(out, summary)
		}
		opts.OrderCallback = func(report sync.OrderReport) {
			RenderOrderReport(out, report, flags.DryRun, flags.Verbose)
		}
		ConfigureReviewFromConfig(&opts, flags, cfg.Categorizer.Rules, in, out, syncLogger)
	}
	orchestrator := sync.NewOrchestrator(provider, serviceClients, store, syncLogger)
	result, err := orchestrator.Run(ctx, opts)
	if err != nil {
		return nil, &stagedError{stage: "sync", err: fmt.Errorf("sync failed: %w", err)}
	}

	if flags.JSON {
		payload, staleErr := buildProviderSyncJSONOutput(target, configuredOwner, flags, result, store, time.Now(), time.Since(started))
		if err := writeJSON(out, payload); err != nil {
			return result, &stagedError{stage: "output", err: fmt.Errorf("failed to write JSON output: %w", err)}
		}
		if staleErr != nil {
			code := exitCodeForProviderSync(result, providerName)
			if code == ExitCodeOK {
				code = ExitCodeError
			}
			return result, &jsonWrittenError{err: staleErr, exitCode: code}
		}
		return result, nil
	}

	FprintSyncSummary(out, result, store, flags.DryRun, true)
	if flags.OrderID == "" {
		FprintStaleUnmatchedSummary(out, store, staleScopesForProvider(providerName, opts.Account, flags.LookbackDays, !target.DistinctLegacy), time.Now())
	}
	return result, nil
}
