package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	openrouterclient "github.com/eshaffer321/itemize/internal/adapters/clients/openrouter"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"golang.org/x/term"
)

const (
	// InitOutcomeConfigured indicates `itemize init` saved and activated a provider.
	InitOutcomeConfigured = "configured"
	// InitOutcomeCanceled indicates the user exited `itemize init` without saving.
	InitOutcomeCanceled = "canceled"
	// InitOutcomeFailed indicates `itemize init` ended due to a non-cancellation error.
	InitOutcomeFailed = "failed"

	initNotTerminalMsg = "stdin is not a terminal; run 'itemize init' in an interactive terminal or 'itemize auth login <provider>'"
)

// InitFlags holds parsed CLI flags for `itemize init`.
type InitFlags struct {
	NoBrowser bool
}

// InitResult summarizes the non-secret outcome of `itemize init` for router telemetry.
type InitResult struct {
	Provider string
	Outcome  string
}

// InitDeps supplies injectable dependencies for `itemize init`.
type InitDeps struct {
	In              io.Reader
	Out             io.Writer
	ErrOut          io.Writer
	IsTerminal      func(io.Reader) bool
	ReadSecret      func(prompt string) (string, error)
	LookupEnv       func(string) (string, bool)
	Config          *config.Config
	Store           credentials.Store
	AuthService     *authsvc.Service
	ProbeLocal      func(context.Context) []localprobe.Server
	OpenBrowser     func(context.Context, string) error
	CheckLLMRecord  func(context.Context, credentials.Record) (doctor.LLMStatus, error)
	DiscoverTargets func(*config.Config) (targets.Discovery, error)
}

type initOutcomeKind int

const (
	outcomeNone initOutcomeKind = iota
	outcomeSaved
	outcomeBack
	outcomeQuit
	outcomeManual
)

type apiKeyProviderSpec struct {
	provider string
	label    string
	keysURL  string
	prompt   string
	note     string
}

var apiKeyProviders = []apiKeyProviderSpec{
	{
		provider: credentials.ProviderAnthropic,
		label:    "Anthropic (Claude)",
		keysURL:  clients.AnthropicKeysURL,
		prompt:   "Paste Anthropic API key: ",
	},
	{
		provider: credentials.ProviderOpenAI,
		label:    "OpenAI",
		keysURL:  clients.OpenAIKeysURL,
		prompt:   "Paste OpenAI API key: ",
	},
	{
		provider: credentials.ProviderGemini,
		label:    "Google AI Studio (Gemini)",
		keysURL:  clients.GeminiKeysURL,
		prompt:   "Paste Google AI Studio API key: ",
		note:     "Note: Google AI Studio's free tier may use prompts to improve Google products; enable paid billing for paid-tier terms.",
	},
}

// ParseInitFlags parses flags for `itemize init`.
func ParseInitFlags(args []string, errOut io.Writer) (InitFlags, error) {
	var flags InitFlags
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)
	fs.BoolVar(&flags.NoBrowser, "no-browser", false, "Print URLs instead of opening a browser")
	fs.Usage = func() {
		printInitUsage(errOut)
	}
	if err := fs.Parse(args); err != nil {
		return flags, err
	}
	if fs.NArg() > 0 {
		return flags, newUsageError("init: unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	return flags, nil
}

func printInitUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = fmt.Fprint(w, `Usage:
  itemize init [-no-browser]

Interactively configure an AI categorizer backend (local Ollama/LM Studio,
ChatGPT or OpenRouter OAuth, or an Anthropic/OpenAI/Google AI Studio API key)
and save it to the local credential store.

Flags:
  -no-browser   Print URLs instead of launching a browser
`)
}

// RunInitWithConfig executes `itemize init` with production dependencies and
// signal-safe terminal handling.
func RunInitWithConfig(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	args []string,
	in io.Reader,
	out, errOut io.Writer,
) (InitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	store := credentials.DefaultStore(logger)
	svc := newDefaultAuthService(store, logger)
	deps := InitDeps{
		In:         in,
		Out:        out,
		ErrOut:     errOut,
		IsTerminal: isReaderTerminal,
		ReadSecret: func(prompt string) (string, error) {
			return readSecretWithReader(sigCtx, in, nil, out, prompt)
		},
		LookupEnv:   os.LookupEnv,
		Config:      cfg,
		Store:       store,
		AuthService: svc,
		ProbeLocal: func(c context.Context) []localprobe.Server {
			return localprobe.Discover(c, localprobe.Options{})
		},
		OpenBrowser: oauth.OpenBrowser,
		CheckLLMRecord: func(c context.Context, rec credentials.Record) (doctor.LLMStatus, error) {
			return checkLLMRecord(c, rec, logger, localprobe.Options{})
		},
		DiscoverTargets: DiscoverTargets,
	}
	return RunInitCommand(sigCtx, deps, logger, args)
}

// RunInitCommand executes the interactive AI setup wizard using deps.
func RunInitCommand(
	ctx context.Context,
	deps InitDeps,
	logger *slog.Logger,
	args []string,
) (InitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	in := deps.In
	if in == nil {
		in = strings.NewReader("")
	}
	out := deps.Out
	if out == nil {
		out = io.Discard
	}
	errOut := deps.ErrOut
	if errOut == nil {
		errOut = io.Discard
	}

	flags, err := ParseInitFlags(args, errOut)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return InitResult{}, err
		}
		return InitResult{Outcome: InitOutcomeFailed}, asUsageError(err)
	}

	isTTY := deps.IsTerminal
	if isTTY == nil {
		isTTY = isReaderTerminal
	}
	if !isTTY(in) {
		return InitResult{Outcome: InitOutcomeFailed}, errors.New(initNotTerminalMsg)
	}

	cfg := deps.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	svc := deps.AuthService
	store := deps.Store
	if svc != nil {
		store = svc.Store()
	}
	if store == nil {
		store = credentials.DefaultStore(logger)
	}
	if svc == nil {
		svc = newDefaultAuthService(store, logger)
	}

	lookupEnv := deps.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	probeLocal := deps.ProbeLocal
	if probeLocal == nil {
		probeLocal = func(c context.Context) []localprobe.Server {
			return localprobe.Discover(c, localprobe.Options{})
		}
	}
	openBrowser := deps.OpenBrowser
	if openBrowser == nil {
		openBrowser = oauth.OpenBrowser
	}
	checkRecord := deps.CheckLLMRecord
	if checkRecord == nil {
		checkRecord = func(c context.Context, rec credentials.Record) (doctor.LLMStatus, error) {
			return checkLLMRecord(c, rec, logger, localprobe.Options{})
		}
	}
	discoverTargets := deps.DiscoverTargets
	if discoverTargets == nil {
		discoverTargets = DiscoverTargets
	}

	w := &initWizard{
		ctx:             ctx,
		cfg:             cfg,
		store:           store,
		svc:             svc,
		in:              in,
		reader:          bufio.NewReader(in),
		out:             out,
		styler:          newOutputStyler(out),
		readSecret:      deps.ReadSecret,
		lookupEnv:       lookupEnv,
		probeLocal:      probeLocal,
		openBrowser:     openBrowser,
		checkRecord:     checkRecord,
		discoverTargets: discoverTargets,
		noBrowser:       flags.NoBrowser,
	}
	if w.readSecret == nil {
		w.readSecret = func(prompt string) (string, error) {
			return readSecretWithReader(ctx, in, w.reader, out, prompt)
		}
	}

	return w.run()
}

type initWizard struct {
	ctx             context.Context
	cfg             *config.Config
	store           credentials.Store
	svc             *authsvc.Service
	in              io.Reader
	reader          *bufio.Reader
	out             io.Writer
	styler          outputStyler
	readSecret      func(string) (string, error)
	lookupEnv       func(string) (string, bool)
	probeLocal      func(context.Context) []localprobe.Server
	openBrowser     func(context.Context, string) error
	checkRecord     func(context.Context, credentials.Record) (doctor.LLMStatus, error)
	discoverTargets func(*config.Config) (targets.Discovery, error)
	noBrowser       bool
}

func (w *initWizard) run() (InitResult, error) {
	w.printf("%s\n", w.styler.wrap(ansiBold, "itemize init — AI setup"))
	if res, err := clients.ResolveBackendWithStore(w.cfg, w.store, nil); err == nil && res.Backend != nil {
		info := res.Backend.Info()
		if info.Model != "" {
			w.printf("Current: %s (%s) [source: %s]\n", info.Provider, formatTerminalSafe(info.Model), res.Source)
		} else {
			w.printf("Current: %s [source: %s]\n", info.Provider, res.Source)
		}
	}

	servers := w.probeLocal(w.ctx)
	if w.ctx.Err() != nil {
		return InitResult{Outcome: InitOutcomeCanceled}, nil
	}

	for {
		usable := usableLocalServers(servers)
		w.printTopMenu(usable)
		choice, err := w.promptLine("Select [1-4, q]: ")
		if err != nil {
			return w.handleInputErr(err)
		}

		action, ok := resolveTopMenuAction(choice, len(usable) > 0)
		if !ok {
			w.printf("Invalid choice %q. Enter 1-4 or q.\n", formatTerminalSafe(choice))
			continue
		}
		if action == "quit" {
			return w.canceled()
		}

		var (
			saved         credentials.Record
			verifiedModel string
			savedBackend  string
			outcome       initOutcomeKind
			runErr        error
			lastProv      string
			oauthPassed   bool
		)
		switch action {
		case "local":
			saved, verifiedModel, savedBackend, outcome, runErr = w.runLocalFlow(&servers)
			lastProv = saved.Provider
		case "chatgpt":
			lastProv = credentials.ProviderChatGPT
			saved, savedBackend, outcome, runErr = w.runOAuthFlow(credentials.ProviderChatGPT)
			verifiedModel = saved.Model
			oauthPassed = outcome == outcomeSaved
		case "openrouter":
			lastProv = credentials.ProviderOpenRouter
			saved, savedBackend, outcome, runErr = w.runOAuthFlow(credentials.ProviderOpenRouter)
			verifiedModel = saved.Model
			oauthPassed = outcome == outcomeSaved
		case "apikey":
			saved, verifiedModel, savedBackend, outcome, runErr = w.runAPIKeyFlow()
			lastProv = saved.Provider
		}

		if runErr != nil {
			if isCancelOrEOF(runErr) {
				return w.canceled()
			}
			return InitResult{Provider: lastProv, Outcome: InitOutcomeFailed}, runErr
		}
		if outcome == outcomeQuit {
			return w.canceled()
		}
		if outcome == outcomeBack || outcome == outcomeNone {
			continue
		}

		w.printPostSaveSummary(saved, oauthPassed, verifiedModel, savedBackend)
		return InitResult{Provider: saved.Provider, Outcome: InitOutcomeConfigured}, nil
	}
}

func (w *initWizard) printTopMenu(usable []localprobe.Server) {
	w.printf("\nChoose how to categorize items:\n")
	if len(usable) > 0 {
		w.printf("  1. Local model (%s)\n", formatUsableServersSummary(usable))
		w.printf("  2. Sign in with ChatGPT\n")
		w.printf("  3. Sign in with OpenRouter (free tier available, no card needed)\n")
		w.printf("  4. Use an API key (Anthropic, OpenAI, Google AI Studio)\n")
	} else {
		w.printf("  1. Sign in with ChatGPT\n")
		w.printf("  2. Sign in with OpenRouter (free tier available, no card needed)\n")
		w.printf("  3. Use an API key (Anthropic, OpenAI, Google AI Studio)\n")
		w.printf("  4. Local model (Ollama / LM Studio)\n")
	}
	w.printf("  [q] Quit\n")
}

func resolveTopMenuAction(input string, localPromoted bool) (string, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(input))
	if trimmed == "q" || trimmed == "quit" {
		return "quit", true
	}
	if localPromoted {
		switch trimmed {
		case "1":
			return "local", true
		case "2":
			return "chatgpt", true
		case "3":
			return "openrouter", true
		case "4":
			return "apikey", true
		}
	} else {
		switch trimmed {
		case "1":
			return "chatgpt", true
		case "2":
			return "openrouter", true
		case "3":
			return "apikey", true
		case "4":
			return "local", true
		}
	}
	return "", false
}

func usableLocalServers(servers []localprobe.Server) []localprobe.Server {
	var out []localprobe.Server
	for _, srv := range servers {
		if !srv.Reachable {
			continue
		}
		if suggestedDiscoveryModel(srv) == "" {
			continue
		}
		out = append(out, srv)
	}
	return out
}

func formatUsableServersSummary(usable []localprobe.Server) string {
	parts := make([]string, 0, len(usable))
	for _, srv := range usable {
		parts = append(parts, fmt.Sprintf("%s: %s", formatTerminalSafe(srv.Name), formatTerminalSafe(suggestedDiscoveryModel(srv))))
	}
	return strings.Join(parts, ", ")
}

func (w *initWizard) runLocalFlow(servers *[]localprobe.Server) (credentials.Record, string, string, initOutcomeKind, error) {
	for {
		usable := usableLocalServers(*servers)
		if len(usable) == 0 {
			w.printLocalSetupHint(*servers)
			choice, err := w.promptLine("[r] Re-check  [m] Enter local URL & model manually  [b] Back  [q] Quit: ")
			if err != nil {
				return credentials.Record{}, "", "", outcomeNone, err
			}
			switch strings.ToLower(strings.TrimSpace(choice)) {
			case "r":
				*servers = w.probeLocal(w.ctx)
				if w.ctx.Err() != nil {
					return credentials.Record{}, "", "", outcomeQuit, nil
				}
				continue
			case "m":
				rec, verModel, savedBackend, outcome, mErr := w.runManualLocalFlow()
				if mErr != nil || outcome == outcomeQuit || outcome == outcomeSaved {
					return rec, verModel, savedBackend, outcome, mErr
				}
				continue
			case "b":
				return credentials.Record{}, "", "", outcomeBack, nil
			case "q":
				return credentials.Record{}, "", "", outcomeQuit, nil
			default:
				w.printf("Invalid choice %q.\n", formatTerminalSafe(choice))
				continue
			}
		}

		srv := usable[0]
		if len(usable) > 1 {
			picked, outcome, pErr := w.pickLocalServer(usable)
			if pErr != nil {
				return credentials.Record{}, "", "", outcome, pErr
			}
			if outcome == outcomeManual {
				rec, verModel, savedBackend, mOutcome, mErr := w.runManualLocalFlow()
				if mErr != nil || mOutcome == outcomeQuit || mOutcome == outcomeSaved {
					return rec, verModel, savedBackend, mOutcome, mErr
				}
				continue
			}
			if outcome != outcomeSaved {
				return credentials.Record{}, "", "", outcome, nil
			}
			srv = picked
		}

		model, outcome, mErr := w.pickLocalModel(srv)
		if mErr != nil {
			return credentials.Record{}, "", "", outcome, mErr
		}
		if outcome == outcomeManual {
			rec, verModel, savedBackend, mOutcome, manErr := w.runManualLocalFlow()
			if manErr != nil || mOutcome == outcomeQuit || mOutcome == outcomeSaved {
				return rec, verModel, savedBackend, mOutcome, manErr
			}
			continue
		}
		if outcome != outcomeSaved {
			return credentials.Record{}, "", "", outcome, nil
		}

		rec := credentials.Record{
			Provider: string(srv.Kind),
			Kind:     credentials.KindLocal,
			BaseURL:  srv.BaseURL,
			Model:    model,
		}
		verModel, savedBackend, outcome, vErr := w.verifyAndSaveRecord(rec)
		if vErr != nil || outcome == outcomeQuit || outcome == outcomeSaved {
			return rec, verModel, savedBackend, outcome, vErr
		}
		if outcome == outcomeBack {
			return credentials.Record{}, "", "", outcomeBack, nil
		}
		// outcomeNone means retry: re-probe so model list stays fresh.
		*servers = w.probeLocal(w.ctx)
	}
}

func (w *initWizard) printLocalSetupHint(servers []localprobe.Server) {
	hasReachableNoChat := false
	for _, srv := range servers {
		if srv.Reachable && suggestedDiscoveryModel(srv) == "" {
			hasReachableNoChat = true
			if srv.Kind == localprobe.KindLMStudio {
				w.printf("\nLM Studio is reachable, but no chat model is loaded. Load a model and start Local Server in LM Studio.\n")
				return
			}
		}
	}
	if hasReachableNoChat {
		w.printf("\nOllama is reachable, but no completion model is pulled. Run 'ollama pull llama3.2' first.\n")
		return
	}
	w.printf("\nNo running local model detected. Start Ollama ('ollama pull llama3.2') or load a model and start Local Server in LM Studio.\n")
}

func (w *initWizard) pickLocalServer(usable []localprobe.Server) (localprobe.Server, initOutcomeKind, error) {
	for {
		w.printf("\nSelect local server:\n")
		for i, srv := range usable {
			w.printf("  %d. %s (%s)\n", i+1, formatTerminalSafe(srv.Name), formatTerminalSafe(suggestedDiscoveryModel(srv)))
		}
		w.printf("  [m] Enter local URL & model manually  [b] Back  [q] Quit\n")
		choice, err := w.promptLine(fmt.Sprintf("Select [1-%d, m, b, q]: ", len(usable)))
		if err != nil {
			return localprobe.Server{}, outcomeNone, err
		}
		lower := strings.ToLower(strings.TrimSpace(choice))
		if lower == "m" {
			return localprobe.Server{}, outcomeManual, nil
		}
		if lower == "b" {
			return localprobe.Server{}, outcomeBack, nil
		}
		if lower == "q" {
			return localprobe.Server{}, outcomeQuit, nil
		}
		idx, convErr := strconv.Atoi(lower)
		if convErr != nil || idx < 1 || idx > len(usable) {
			w.printf("Invalid choice %q.\n", formatTerminalSafe(choice))
			continue
		}
		return usable[idx-1], outcomeSaved, nil
	}
}

func (w *initWizard) pickLocalModel(srv localprobe.Server) (string, initOutcomeKind, error) {
	recModel := suggestedDiscoveryModel(srv)
	selectable := srv.SelectableModels()
	for {
		if len(selectable) > 1 {
			w.printf("\nAvailable %s models: %s\n", formatTerminalSafe(srv.Name), strings.Join(formatTerminalSafeList(selectable), ", "))
			for i, m := range selectable {
				if i >= 8 {
					break
				}
				w.printf("  %d. %s\n", i+1, formatTerminalSafe(m))
			}
		}
		choice, err := w.promptLine(fmt.Sprintf("Model [%s] ([m] Manual URL, [b] Back, [q] Quit): ", formatTerminalSafe(recModel)))
		if err != nil {
			return "", outcomeNone, err
		}
		trimmed := strings.TrimSpace(choice)
		lower := strings.ToLower(trimmed)
		if lower == "m" {
			return "", outcomeManual, nil
		}
		if lower == "b" {
			return "", outcomeBack, nil
		}
		if lower == "q" {
			return "", outcomeQuit, nil
		}
		if trimmed == "" {
			return recModel, outcomeSaved, nil
		}
		if idx, convErr := strconv.Atoi(trimmed); convErr == nil && idx >= 1 && idx <= len(selectable) {
			return selectable[idx-1], outcomeSaved, nil
		}
		if hasControlChars(trimmed) {
			w.printf("Model name cannot contain control characters.\n")
			continue
		}
		if srv.IsKnownNonCompletionModel(trimmed) {
			w.printf("Model %q does not support chat completion; pick a chat model instead.\n", formatTerminalSafe(trimmed))
			continue
		}
		return trimmed, outcomeSaved, nil
	}
}

func (w *initWizard) runManualLocalFlow() (credentials.Record, string, string, initOutcomeKind, error) {
	for {
		var baseURL string
		var provider string
		for {
			rawURL, err := w.promptLine(fmt.Sprintf("Local base URL [%s] ([b] Back, [q] Quit): ", localprobe.DefaultOllamaBaseURL))
			if err != nil {
				return credentials.Record{}, "", "", outcomeNone, err
			}
			trimmed := strings.TrimSpace(rawURL)
			lower := strings.ToLower(trimmed)
			if lower == "b" {
				return credentials.Record{}, "", "", outcomeBack, nil
			}
			if lower == "q" {
				return credentials.Record{}, "", "", outcomeQuit, nil
			}
			if trimmed == "" {
				trimmed = localprobe.DefaultOllamaBaseURL
			}
			normURL, normProv, urlErr := validateManualLocalURL(trimmed)
			if urlErr != nil {
				w.printf("%s %s\n", w.styler.wrap(ansiRed, "✗"), sanitizeHintText(urlErr.Error()))
				continue
			}
			baseURL = normURL
			provider = normProv
			break
		}

		for {
			model, err := w.promptLine("Model name (e.g. llama3.2) ([b] Back, [q] Quit): ")
			if err != nil {
				return credentials.Record{}, "", "", outcomeNone, err
			}
			trimmed := strings.TrimSpace(model)
			lower := strings.ToLower(trimmed)
			if lower == "b" {
				return credentials.Record{}, "", "", outcomeBack, nil
			}
			if lower == "q" {
				return credentials.Record{}, "", "", outcomeQuit, nil
			}
			if trimmed == "" || hasControlChars(trimmed) {
				w.printf("Enter a valid non-empty model name.\n")
				continue
			}
			rec := credentials.Record{
				Provider: provider,
				Kind:     credentials.KindLocal,
				BaseURL:  baseURL,
				Model:    trimmed,
			}
			verModel, savedBackend, outcome, vErr := w.verifyAndSaveRecord(rec)
			if vErr != nil || outcome == outcomeQuit || outcome == outcomeSaved || outcome == outcomeBack {
				return rec, verModel, savedBackend, outcome, vErr
			}
			// Retry: break inner model loop so user can adjust URL or model.
			break
		}
	}
}

func validateManualLocalURL(raw string) (normalizedURL string, provider string, err error) {
	trimmed := strings.TrimSpace(raw)
	u, parseErr := url.Parse(trimmed)
	if parseErr != nil || u.Hostname() == "" {
		return "", "", errors.New("invalid local URL: must be an http:// or https:// loopback URL")
	}
	if u.User != nil {
		return "", "", errors.New("invalid local URL: must not include userinfo credentials")
	}
	if !httpsec.IsLoopbackHost(u.Hostname()) {
		return "", "", fmt.Errorf("invalid local URL: host %q must be localhost or a loopback IP", formatTerminalSafe(u.Hostname()))
	}
	norm, secErr := httpsec.SecureEndpointURL(trimmed, "", httpsec.EndpointOptions{
		Label:              "local base URL",
		DisallowRemoteHTTP: true,
	})
	if secErr != nil {
		return "", "", secErr
	}
	kind, ok := localprobe.DetectKindFromBaseURL(norm)
	if ok {
		return norm, string(kind), nil
	}
	return norm, credentials.ProviderOllama, nil
}

func (w *initWizard) runOAuthFlow(provider string) (credentials.Record, string, initOutcomeKind, error) {
	for {
		w.printf("\nStarting %s sign-in...\n", providerDisplayName(provider))
		rec, err := runOAuthLoginFlow(w.ctx, w.svc, provider, "", w.noBrowser, w.openBrowser, w.out)
		if err == nil {
			return rec, "", outcomeSaved, nil
		}
		var cleanupErr *credentials.FallbackCleanupError
		if errors.As(err, &cleanupErr) {
			w.printf("%s %s\n", w.styler.wrap(ansiYellow, "!"), sanitizeHintText(cleanupErr.Error()))
			return rec, credentials.BackendKeyring, outcomeSaved, nil
		}
		if isCancelOrEOF(err) {
			return credentials.Record{}, "", outcomeQuit, nil
		}
		w.printf("%s Sign-in failed: %s\n", w.styler.wrap(ansiRed, "✗"), sanitizeHintText(err.Error()))
		action, pErr := w.promptRetryBackQuit()
		if pErr != nil {
			return credentials.Record{}, "", outcomeNone, pErr
		}
		if action != outcomeNone {
			return credentials.Record{}, "", action, nil
		}
	}
}

func (w *initWizard) runAPIKeyFlow() (credentials.Record, string, string, initOutcomeKind, error) {
	for {
		w.printf("\nSelect an API key provider:\n")
		for i, p := range apiKeyProviders {
			w.printf("  %d. %s\n", i+1, p.label)
		}
		w.printf("  [b] Back  [q] Quit\n")
		choice, err := w.promptLine("Select [1-3, b, q]: ")
		if err != nil {
			return credentials.Record{}, "", "", outcomeNone, err
		}
		lower := strings.ToLower(strings.TrimSpace(choice))
		if lower == "b" {
			return credentials.Record{}, "", "", outcomeBack, nil
		}
		if lower == "q" {
			return credentials.Record{}, "", "", outcomeQuit, nil
		}
		idx, convErr := strconv.Atoi(lower)
		if convErr != nil || idx < 1 || idx > len(apiKeyProviders) {
			w.printf("Invalid choice %q.\n", formatTerminalSafe(choice))
			continue
		}
		spec := apiKeyProviders[idx-1]

		w.printf("\nGet an API key at: %s\n", spec.keysURL)
		if spec.note != "" {
			w.printf("%s\n", spec.note)
		}
		if !w.noBrowser && w.openBrowser != nil {
			ans, bErr := w.promptLine("Open in browser? [y/N]: ")
			if bErr != nil {
				return credentials.Record{Provider: spec.provider}, "", "", outcomeNone, bErr
			}
			if strings.EqualFold(strings.TrimSpace(ans), "y") || strings.EqualFold(strings.TrimSpace(ans), "yes") {
				if openErr := w.openBrowser(w.ctx, spec.keysURL); openErr != nil {
					w.printf("Could not open browser (%s); open the URL above manually.\n", sanitizeHintText(openErr.Error()))
				}
			}
		}

		for {
			rawKey, sErr := w.readSecret(spec.prompt)
			if sErr != nil {
				if isCancelOrEOF(sErr) {
					return credentials.Record{}, "", "", outcomeQuit, nil
				}
				return credentials.Record{Provider: spec.provider}, "", "", outcomeNone, sErr
			}
			key := strings.TrimSpace(rawKey)
			if key == "" || hasControlChars(key) {
				w.printf("API key cannot be empty or contain control characters.\n")
				action, pErr := w.promptRetryBackQuit()
				if pErr != nil {
					return credentials.Record{Provider: spec.provider}, "", "", outcomeNone, pErr
				}
				if action == outcomeBack {
					break
				}
				if action == outcomeQuit {
					return credentials.Record{}, "", "", outcomeQuit, nil
				}
				continue
			}

			rec := credentials.Record{
				Provider: spec.provider,
				Kind:     credentials.KindAPIKey,
				APIKey:   key,
			}
			verModel, savedBackend, outcome, vErr := w.verifyAndSaveRecord(rec)
			if vErr != nil || outcome == outcomeQuit || outcome == outcomeSaved {
				return rec, verModel, savedBackend, outcome, vErr
			}
			if outcome == outcomeBack {
				break
			}
		}
	}
}

func (w *initWizard) verifyAndSaveRecord(rec credentials.Record) (string, string, initOutcomeKind, error) {
	w.printf("Verifying %s...\n", rec.Provider)
	status, checkErr := w.checkRecord(w.ctx, rec)
	if checkErr != nil {
		if isCancelOrEOF(checkErr) {
			return "", "", outcomeQuit, nil
		}
		w.printf("%s Verification failed: %s\n", w.styler.wrap(ansiRed, "✗"), sanitizeHintText(checkErr.Error()))
		if strings.TrimSpace(status.FixHint) != "" {
			w.printf("  Hint: %s\n", sanitizeHintText(status.FixHint))
		}
		action, pErr := w.promptRetryBackQuit()
		return "", "", action, pErr
	}

	savedBackend := ""
	if err := w.svc.SaveActiveRecord(w.ctx, rec); err != nil {
		if isCancelOrEOF(err) {
			return "", "", outcomeQuit, nil
		}
		var cleanupErr *credentials.FallbackCleanupError
		if errors.As(err, &cleanupErr) {
			savedBackend = credentials.BackendKeyring
			w.printf("%s %s\n", w.styler.wrap(ansiYellow, "!"), sanitizeHintText(cleanupErr.Error()))
		} else {
			return "", "", outcomeNone, err
		}
	}
	for _, warn := range status.Warnings {
		w.printf("%s %s\n", w.styler.wrap(ansiYellow, "!"), sanitizeHintText(warn))
	}
	return status.Model, savedBackend, outcomeSaved, nil
}

func (w *initWizard) promptRetryBackQuit() (initOutcomeKind, error) {
	for {
		choice, err := w.promptLine("[r] Retry  [b] Back  [q] Quit: ")
		if err != nil {
			return outcomeNone, err
		}
		switch strings.ToLower(strings.TrimSpace(choice)) {
		case "r":
			return outcomeNone, nil
		case "b":
			return outcomeBack, nil
		case "q":
			return outcomeQuit, nil
		default:
			w.printf("Invalid choice %q.\n", formatTerminalSafe(choice))
		}
	}
}

func (w *initWizard) printPostSaveSummary(saved credentials.Record, oauthValidated bool, verifiedModel, savedBackend string) {
	storeBackend := savedBackend
	storePath := ""
	if storeBackend == "" {
		storeInfo := w.store.Info(w.ctx)
		storeBackend = storeInfo.Backend
		storePath = storeInfo.Path
	}
	modelPart := ""
	if strings.TrimSpace(saved.Model) != "" {
		modelPart = fmt.Sprintf(" (%s)", formatTerminalSafe(saved.Model))
	}
	if storeBackend == credentials.BackendFile && storePath != "" {
		w.printf("%s Saved %s%s in %s (%s)\n", w.styler.wrap(ansiGreen, "✓"), saved.Provider, modelPart, storeBackend, storePath)
	} else {
		w.printf("%s Saved %s%s in %s\n", w.styler.wrap(ansiGreen, "✓"), saved.Provider, modelPart, storeBackend)
	}
	if oauthValidated && saved.Provider == credentials.ProviderOpenRouter {
		orModel := strings.TrimSpace(saved.Model)
		if orModel == "" {
			orModel = openrouterclient.DefaultModel
		}
		w.printf("  Default OpenRouter model: %s\n", formatTerminalSafe(orModel))
	}

	w.printShadowWarning(saved, verifiedModel)
	w.printNextStep()
}

func (w *initWizard) printShadowWarning(saved credentials.Record, verifiedModel string) {
	expectedModel := strings.TrimSpace(saved.Model)
	if expectedModel == "" {
		expectedModel = strings.TrimSpace(verifiedModel)
	}
	shadow := clients.InspectRecordShadow(w.cfg, w.store, saved, expectedModel, w.lookupEnv)
	if !shadow.Shadowed {
		return
	}

	if shadow.ResolveErr != nil {
		w.printf("%s Active configuration overrides saved %s (%s)\n",
			w.styler.wrap(ansiYellow, "!"), saved.Provider, sanitizeHintText(shadow.ResolveErr.Error()))
	} else if shadow.EffectiveProvider != "" {
		isLocalSaved := saved.Provider == credentials.ProviderOllama || saved.Provider == credentials.ProviderLMStudio
		if isLocalSaved && strings.TrimSpace(saved.BaseURL) != "" && shadow.EffectiveProvider == saved.Provider &&
			shadow.EffectiveModel == expectedModel {
			w.printf("%s Saved %s endpoint (%s) is shadowed by %s [source: %s]\n",
				w.styler.wrap(ansiYellow, "!"), saved.Provider, httpsec.FormatEndpoint(saved.BaseURL), shadow.EffectiveEndpoint, shadow.EffectiveSource)
		} else if shadow.EffectiveModel != "" {
			w.printf("%s Saved %s is currently shadowed by %s (%s) [source: %s]\n",
				w.styler.wrap(ansiYellow, "!"), saved.Provider, shadow.EffectiveProvider, formatTerminalSafe(shadow.EffectiveModel), shadow.EffectiveSource)
		} else {
			w.printf("%s Saved %s is currently shadowed by %s [source: %s]\n",
				w.styler.wrap(ansiYellow, "!"), saved.Provider, shadow.EffectiveProvider, shadow.EffectiveSource)
		}
	}
	if len(shadow.EnvVars) > 0 {
		w.printf("  Run: unset %s\n", strings.Join(shadow.EnvVars, " "))
	}
	if len(shadow.YAMLKeys) > 0 {
		w.printf("  Update or remove in config.yaml: %s\n", strings.Join(shadow.YAMLKeys, ", "))
	}
}

func (w *initWizard) printNextStep() {
	hasMonarch := strings.TrimSpace(w.cfg.GetAPIKey(w.cfg.Monarch.Cookie, "MONARCH_COOKIE")) != ""
	hasRetailer := false
	retailerErr := w.discoverTargets == nil
	if w.discoverTargets != nil {
		disc, dErr := w.discoverTargets(w.cfg)
		if dErr != nil {
			retailerErr = true
		} else {
			runnable, _, rErr := targets.Resolve(w.cfg, disc, targets.Filter{}, nil, nil)
			if rErr != nil {
				retailerErr = true
			} else {
				for _, t := range runnable {
					if t.Configured {
						hasRetailer = true
						break
					}
				}
			}
		}
	}

	switch {
	case hasMonarch && hasRetailer:
		w.printf("Next: run 'itemize sync -dry-run' (or 'itemize doctor' to verify everything).\n")
	case hasMonarch && retailerErr:
		w.printf("Next: run 'itemize doctor' to verify setup.\n")
	case !hasMonarch && (hasRetailer || retailerErr):
		w.printf("Next: export MONARCH_COOKIE (from app.monarch.com) and run 'itemize doctor'.\n")
	case hasMonarch && !hasRetailer:
		w.printf("Next: connect a retailer (see docs/providers.md) and run 'itemize doctor'.\n")
	default:
		w.printf("Next: export MONARCH_COOKIE, connect a retailer (see docs/providers.md), and run 'itemize doctor'.\n")
	}
}

func (w *initWizard) promptLine(prompt string) (string, error) {
	if prompt != "" {
		w.printf("%s", prompt)
	}
	return readLineWithContext(w.ctx, w.reader)
}

func (w *initWizard) handleInputErr(err error) (InitResult, error) {
	if isCancelOrEOF(err) {
		return w.canceled()
	}
	return InitResult{Outcome: InitOutcomeFailed}, err
}

func (w *initWizard) canceled() (InitResult, error) {
	w.printf("\nSetup canceled; no credentials changed.\n")
	return InitResult{Outcome: InitOutcomeCanceled}, nil
}

func (w *initWizard) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(w.out, format, args...)
}

func providerDisplayName(provider string) string {
	switch provider {
	case credentials.ProviderChatGPT:
		return "ChatGPT"
	case credentials.ProviderOpenRouter:
		return "OpenRouter"
	default:
		return provider
	}
}

func isCancelOrEOF(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, io.EOF)
}

func readLineWithContext(ctx context.Context, r *bufio.Reader) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	type lineResult struct {
		line string
		err  error
	}
	ch := make(chan lineResult, 1)
	go func() {
		line, err := r.ReadString('\n')
		ch <- lineResult{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.err != nil {
			if errors.Is(res.err, io.EOF) && strings.TrimSpace(res.line) != "" {
				return strings.TrimSpace(res.line), nil
			}
			return "", res.err
		}
		return strings.TrimSpace(res.line), nil
	}
}

func readSecretWithReader(ctx context.Context, in io.Reader, fallbackReader *bufio.Reader, out io.Writer, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if f, ok := in.(*os.File); ok {
		if fd, ok := fileFD(f); ok && term.IsTerminal(fd) {
			secret, err := readTerminalSecretPlatform(ctx, fd, func() {
				if out != nil && prompt != "" {
					_, _ = fmt.Fprint(out, prompt)
				}
			})
			if out != nil {
				_, _ = fmt.Fprintln(out)
			}
			return secret, err
		}
	}
	if out != nil && prompt != "" {
		_, _ = fmt.Fprint(out, prompt)
	}
	if fallbackReader == nil {
		fallbackReader = bufio.NewReader(in)
	}
	return readLineWithContext(ctx, fallbackReader)
}

func fileFD(f *os.File) (int, bool) {
	if f == nil {
		return 0, false
	}
	raw := f.Fd()
	if raw > uintptr(math.MaxInt) {
		return 0, false
	}
	return int(raw), true
}
