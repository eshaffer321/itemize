package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	openrouterclient "github.com/eshaffer321/itemize/internal/adapters/clients/openrouter"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

// AuthDeps supplies injectable dependencies for `itemize auth` subcommands.
type AuthDeps struct {
	Store          credentials.Store
	Service        *authsvc.Service
	OpenBrowser    func(ctx context.Context, targetURL string) error
	ResolveBackend func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (clients.BackendResolution, error)
}

// EffectiveBackendJSON describes the resolved LLM backend and its precedence source.
type EffectiveBackendJSON struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Source   string `json:"source,omitempty"`
	Error    string `json:"error,omitempty"`
}

// AuthStatusJSON is the structured JSON output for `itemize auth status -json`.
type AuthStatusJSON struct {
	OK                  bool                         `json:"ok"`
	Command             string                       `json:"command"`
	Store               string                       `json:"store"`
	StorePath           string                       `json:"store_path,omitempty"`
	ActiveProvider      string                       `json:"active_provider,omitempty"`
	Credentials         []credentials.RedactedStatus `json:"credentials"`
	RegisteredProviders []string                     `json:"registered_providers"`
	EffectiveBackend    EffectiveBackendJSON         `json:"effective_backend"`
}

// AuthLoginJSON is the structured JSON output for `itemize auth login ... -json`.
type AuthLoginJSON struct {
	OK         bool                       `json:"ok"`
	Command    string                     `json:"command"`
	Store      string                     `json:"store"`
	StorePath  string                     `json:"store_path,omitempty"`
	Credential credentials.RedactedStatus `json:"credential"`
}

// AuthLogoutJSON is the structured JSON output for `itemize auth logout ... -json`.
type AuthLogoutJSON struct {
	OK       bool   `json:"ok"`
	Command  string `json:"command"`
	Provider string `json:"provider"`
}

func newDefaultAuthService(store credentials.Store, logger *slog.Logger) *authsvc.Service {
	svc := authsvc.NewService(store, logger)
	svc.RegisterProvider(openaiclient.NewSIWCAuthProvider(openaiclient.SIWCOptions{
		Store:  store,
		Logger: logger,
	}))
	svc.RegisterProvider(openrouterclient.NewAuthProvider(openrouterclient.AuthOptions{
		Logger: logger,
	}))
	return svc
}

// RunAuthWithConfig runs `itemize auth` using production store, browser,
// and registered OAuth login providers (ChatGPT SIWC and OpenRouter PKCE).
func RunAuthWithConfig(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	args []string,
	out, errOut io.Writer,
) error {
	store := credentials.DefaultStore(logger)
	svc := newDefaultAuthService(store, logger)
	return RunAuthCommand(ctx, cfg, AuthDeps{Store: store, Service: svc}, logger, args, out, errOut)
}

// RunAuthCommand executes `itemize auth <login|status|logout>`.
func RunAuthCommand(
	ctx context.Context,
	cfg *config.Config,
	deps AuthDeps,
	logger *slog.Logger,
	args []string,
	out, errOut io.Writer,
) error {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	svc := deps.Service
	store := deps.Store
	if svc != nil {
		store = svc.Store()
	}
	if store == nil {
		store = credentials.DefaultStore(logger)
	}
	if svc == nil {
		svc = authsvc.NewService(store, logger)
	}
	openBrowser := deps.OpenBrowser
	if openBrowser == nil {
		openBrowser = oauth.OpenBrowser
	}
	resolveBackend := deps.ResolveBackend
	if resolveBackend == nil {
		resolveBackend = clients.ResolveBackendWithStore
	}

	if len(args) == 0 {
		printAuthUsage(errOut)
		return newUsageError("auth: subcommand required (expected login, status, or logout)")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	if sub == "-h" || sub == "--help" || sub == "help" {
		printAuthUsage(out)
		return flag.ErrHelp
	}

	switch sub {
	case "status":
		return runAuthStatus(ctx, cfg, store, svc, resolveBackend, rest, out, errOut)
	case "login":
		return runAuthLogin(ctx, cfg, store, svc, openBrowser, resolveBackend, rest, out, errOut)
	case "logout":
		return runAuthLogout(ctx, svc, rest, out, errOut)
	default:
		return newUsageError("auth: unknown subcommand %q (expected login, status, or logout)", sub)
	}
}

func runAuthStatus(
	ctx context.Context,
	cfg *config.Config,
	store credentials.Store,
	svc *authsvc.Service,
	resolveBackend func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (clients.BackendResolution, error),
	args []string,
	out, errOut io.Writer,
) (resultErr error) {
	var jsonOut bool
	fs := flag.NewFlagSet("auth status", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Var(preservingBoolFlag{value: &jsonOut}, "json", "Emit structured JSON output on stdout")

	jsonMode := false
	defer wrapJSONMode(&resultErr, &jsonMode)

	err := fs.Parse(args)
	jsonMode = resolveFlagJSON(fs, args, jsonOut, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return asUsageError(err)
	}
	if fs.NArg() > 0 {
		return newUsageError("auth status: unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	status, err := svc.Status(ctx)
	if err != nil {
		return err
	}

	var eff EffectiveBackendJSON
	var resolveErr error
	if res, rErr := resolveBackend(cfg, store, nil); rErr == nil && res.Backend != nil {
		info := res.Backend.Info()
		eff = EffectiveBackendJSON{
			Provider: info.Provider,
			Model:    info.Model,
			Endpoint: sanitizeStatusEndpoint(res.Backend.Endpoint()),
			Source:   res.Source,
		}
	} else if rErr != nil {
		resolveErr = rErr
		eff = EffectiveBackendJSON{Error: rErr.Error()}
	}

	if jsonOut {
		return writeJSON(out, AuthStatusJSON{
			OK:                  true,
			Command:             "auth status",
			Store:               status.Store.Backend,
			StorePath:           status.Store.Path,
			ActiveProvider:      status.ActiveProvider,
			Credentials:         status.Credentials,
			RegisteredProviders: status.RegisteredProviders,
			EffectiveBackend:    eff,
		})
	}

	var writeErr error
	writef := func(format string, a ...any) {
		if writeErr == nil {
			_, writeErr = fmt.Fprintf(out, format, a...)
		}
	}
	writeln := func(a ...any) {
		if writeErr == nil {
			_, writeErr = fmt.Fprintln(out, a...)
		}
	}

	if status.Store.Backend == credentials.BackendFile && status.Store.Path != "" {
		writef("Credential store: %s (%s)\n", status.Store.Backend, status.Store.Path)
	} else {
		writef("Credential store: %s\n", status.Store.Backend)
	}

	if eff.Provider != "" {
		if eff.Model != "" {
			writef("Effective backend: %s (%s) [source: %s]\n", eff.Provider, eff.Model, eff.Source)
		} else {
			writef("Effective backend: %s [source: %s]\n", eff.Provider, eff.Source)
		}
		if eff.Provider == credentials.ProviderOpenRouter {
			if openrouterclient.IsFreeModel(eff.Model) {
				writeln("OpenRouter tier note: free model selected (20 RPM / 50 RPD without credits; 1,000 RPD with >=$10 lifetime credits). Paid models require OpenRouter credits.")
			} else {
				writeln("OpenRouter tier note: paid model selected (requires OpenRouter credits at https://openrouter.ai/settings/credits; free option: openrouter/free).")
			}
		}
	} else if eff.Error != "" && !errors.Is(resolveErr, clients.ErrNoLLMConfigured) {
		writef("Effective backend: not configured (%s)\n", eff.Error)
	} else {
		writef("Effective backend: not configured\n")
	}

	if status.ActiveProvider != "" {
		writef("Active stored provider: %s\n", status.ActiveProvider)
	}

	if len(status.Credentials) == 0 {
		writeln("Saved credentials: (none)")
		return writeErr
	}
	writeln("Saved credentials:")
	for _, c := range status.Credentials {
		secretState := "no secret"
		if c.HasSecret {
			secretState = "secret stored (redacted)"
		}
		if c.Expired {
			secretState += ", expired"
		}
		modelPart := ""
		if c.Model != "" {
			modelPart = ", model=" + c.Model
		}
		writef("  - %s (%s, %s%s)\n", c.Provider, c.Kind, secretState, modelPart)
	}
	return writeErr
}

func sanitizeStatusEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid endpoint>"
	}
	return (&url.URL{
		Scheme: strings.ToLower(u.Scheme),
		Host:   u.Host,
	}).String()
}

func runAuthLogin(
	ctx context.Context,
	cfg *config.Config,
	store credentials.Store,
	svc *authsvc.Service,
	openBrowser func(ctx context.Context, targetURL string) error,
	resolveBackend func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (clients.BackendResolution, error),
	args []string,
	out, errOut io.Writer,
) (resultErr error) {
	var noBrowser bool
	var model string
	var jsonOut bool

	fs := flag.NewFlagSet("auth login", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.BoolVar(&noBrowser, "no-browser", false, "Print login URL instead of launching a browser")
	fs.StringVar(&model, "model", "", "Default model override for this provider")
	fs.Var(preservingBoolFlag{value: &jsonOut}, "json", "Emit structured JSON output on stdout")

	jsonMode := false
	defer wrapJSONMode(&resultErr, &jsonMode)

	pos, flagArgs, err := parseFlagsAndPositionals(fs, args)
	jsonMode = resolveFlagJSON(fs, flagArgs, jsonOut, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return asUsageError(err)
	}
	if len(pos) == 0 {
		return newUsageError("auth login: <provider> is required")
	}
	if len(pos) > 1 {
		return newUsageError("auth login: unexpected positional arguments: %s", strings.Join(pos[1:], " "))
	}
	provider := strings.ToLower(strings.TrimSpace(pos[0]))
	if _, ok := svc.Provider(provider); !ok {
		registered := svc.Providers()
		if len(registered) == 0 {
			return newUsageError("auth login: unknown provider %q (no OAuth login providers are registered yet)", provider)
		}
		return newUsageError("auth login: unknown provider %q (available: %s)", provider, strings.Join(registered, ", "))
	}

	promptOut := out
	if jsonOut {
		promptOut = errOut
	}
	rec, err := runOAuthLoginFlow(ctx, svc, provider, strings.TrimSpace(model), noBrowser, openBrowser, promptOut)
	if err != nil {
		return err
	}
	cred := rec.Redacted(time.Now().UTC())

	storeInfo := store.Info(ctx)
	if jsonOut {
		return writeJSON(out, AuthLoginJSON{
			OK:         true,
			Command:    "auth login",
			Store:      storeInfo.Backend,
			StorePath:  storeInfo.Path,
			Credential: cred,
		})
	}
	if storeInfo.Backend == credentials.BackendFile && storeInfo.Path != "" {
		_, _ = fmt.Fprintf(out, "Logged in to %s (stored in %s: %s)\n", cred.Provider, storeInfo.Backend, storeInfo.Path)
	} else {
		_, _ = fmt.Fprintf(out, "Logged in to %s (stored in %s)\n", cred.Provider, storeInfo.Backend)
	}
	if cred.Provider == credentials.ProviderOpenRouter {
		savedModel := cred.Model
		if savedModel == "" {
			savedModel = openrouterclient.DefaultModel
		}
		effectiveModel := savedModel
		if resolveBackend != nil {
			if res, rErr := resolveBackend(cfg, store, nil); rErr == nil && res.Backend != nil {
				info := res.Backend.Info()
				if info.Provider == credentials.ProviderOpenRouter && strings.TrimSpace(info.Model) != "" {
					effectiveModel = strings.TrimSpace(info.Model)
				}
			}
		}
		if effectiveModel != savedModel {
			_, _ = fmt.Fprintf(out, "Saved OpenRouter model: %s (overridden by config/env to effective model %s).\n", savedModel, effectiveModel)
		} else {
			_, _ = fmt.Fprintf(out, "Saved OpenRouter model: %s (overridable via OPENROUTER_MODEL or openrouter.model in config.yaml).\n", savedModel)
		}
		if openrouterclient.IsFreeModel(effectiveModel) {
			_, _ = fmt.Fprintf(out, "OpenRouter free tier (%s): no credit card required (20 RPM / 50 RPD, or 1,000 RPD with >=$10 lifetime credits). Paid models (e.g. anthropic/claude-haiku-4.5) require OpenRouter credits at https://openrouter.ai/settings/credits\n", effectiveModel)
		} else {
			_, _ = fmt.Fprintf(out, "OpenRouter model %s requires OpenRouter credits (https://openrouter.ai/settings/credits). For zero-cost usage without a card, use %s (20 RPM / 50 RPD).\n", effectiveModel, openrouterclient.DefaultModel)
		}
	}
	return nil
}

func runAuthLogout(
	ctx context.Context,
	svc *authsvc.Service,
	args []string,
	out, errOut io.Writer,
) (resultErr error) {
	var jsonOut bool
	fs := flag.NewFlagSet("auth logout", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Var(preservingBoolFlag{value: &jsonOut}, "json", "Emit structured JSON output on stdout")

	jsonMode := false
	defer wrapJSONMode(&resultErr, &jsonMode)

	pos, flagArgs, err := parseFlagsAndPositionals(fs, args)
	jsonMode = resolveFlagJSON(fs, flagArgs, jsonOut, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return asUsageError(err)
	}
	if len(pos) == 0 {
		return newUsageError("auth logout: <provider> is required")
	}
	if len(pos) > 1 {
		return newUsageError("auth logout: unexpected positional arguments: %s", strings.Join(pos[1:], " "))
	}
	provider := strings.ToLower(strings.TrimSpace(pos[0]))
	if err := svc.Logout(ctx, provider); err != nil {
		return err
	}
	if jsonOut {
		return writeJSON(out, AuthLogoutJSON{
			OK:       true,
			Command:  "auth logout",
			Provider: provider,
		})
	}
	_, _ = fmt.Fprintf(out, "Removed saved credentials for %s\n", provider)
	return nil
}

func printAuthUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = fmt.Fprint(w, `Usage:
  itemize auth status [-json]
  itemize auth login <provider> [-no-browser] [-model <id>] [-json]
  itemize auth logout <provider> [-json]
`)
}

func newUsageError(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
}

func runOAuthLoginFlow(
	ctx context.Context,
	svc *authsvc.Service,
	provider string,
	model string,
	noBrowser bool,
	openBrowser func(ctx context.Context, targetURL string) error,
	promptOut io.Writer,
) (credentials.Record, error) {
	if promptOut == nil {
		promptOut = io.Discard
	}
	flow, err := svc.StartLogin(ctx, provider, authsvc.LoginOptions{
		Model:       strings.TrimSpace(model),
		NoBrowser:   noBrowser,
		OpenBrowser: openBrowser,
	})
	if err != nil {
		return credentials.Record{}, err
	}
	defer func() {
		if flow.Cancel != nil {
			flow.Cancel()
		}
	}()

	if flow.AuthURL != "" {
		browserConfirmed := false
		if !noBrowser && openBrowser != nil {
			if openErr := openBrowser(ctx, flow.AuthURL); openErr == nil {
				browserConfirmed = true
			}
		}
		if _, promptErr := fmt.Fprintf(promptOut, "Open this URL in your browser to sign in:\n  %s\n", flow.AuthURL); promptErr != nil && !browserConfirmed {
			flow.Cancel()
			return credentials.Record{}, fmt.Errorf("write sign-in prompt: %w", promptErr)
		}
	}

	return flow.Wait(ctx)
}

// isAuthHelpError reports whether err is flag.ErrHelp (exported for router handling).
func isAuthHelpError(err error) bool {
	return errors.Is(err, flag.ErrHelp)
}
