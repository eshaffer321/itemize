package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
)

// PrintUsage writes the top-level itemize CLI usage and environment variable
// reference to w.
func PrintUsage(w io.Writer) error {
	if w == nil {
		return nil
	}
	_, err := fmt.Fprint(w, `Usage: itemize <command> [flags]

Commands:
  sync        Sync all enabled and configured providers & accounts
  status      Show recent sync runs, pending/provisional/failed orders, or order details
  history     List stored orders from local SQLite, or inspect a single order ID
  doctor      Check storage, Monarch, LLM categorizer, rules, and provider logins
  serve       Start the local HTTP API server and embedded Web UI
  ui          Start the local Web UI server and open it in your default browser
  amazon      Sync Amazon orders
  amazon setup -account <name>
              Create an Amazon account and open Chromium for sign-in
  amazon returns -account <name>
              Read Amazon's return/refund ledger as JSON
  costco      Sync Costco orders
  walmart     Sync Walmart orders
  target      Sync Target in-store and online orders
  homedepot   Sync Home Depot in-store and online orders
  target set-session -account <name>
              Save a target.com login from a DevTools 'Copy as cURL' read on stdin
  target refresh -account <name>
              Renew the saved Target login now (syncs renew it automatically)
  target orders -account <name> [-days N | -order-id ID]
              Print Target orders as itemize reads them (JSON); does not touch Monarch
  cache list [filter]
              List cached item-to-category mappings
  cache delete <pattern>
              Delete cached item mappings matching pattern
  cache clear Clear all cached item mappings
  cache suggest-rules [-min-hits N] [-limit N]
              Suggest deterministic config.yaml rules from user/learned cache entries
  unmatched [list|dismiss|clear] [-json]
              Inspect, retry, or dismiss unmatched orders awaiting Monarch charges
  learn [-days N] [-dry-run] [-provider P] [-yes] [-include-multi-item] [-json]
              Learn categories you corrected in Monarch into the cache
  undo <order-id> [-dry-run] [-yes]
              Revert Monarch changes for an order and reset local dedup state
  undo -last [-provider P] [-dry-run] [-yes]
              Revert the most recently processed order
  owners [list|set|clear]
              List or assign Monarch transaction owners to provider accounts
  init [-no-browser]
              Interactively set up an AI categorizer provider
  auth [status|login|logout]
              Manage local AI provider credentials in the OS keyring or fallback file
  connect <target> [-account <name>] [-browser <path>] [-paste] [-timeout 5m] [-json]
              Guided browser sign-in for Monarch, Amazon, Walmart, or Costco (pure-Go CDP, zero Playwright)
  disconnect <target> [-account <name>] [-json]
              Remove saved credentials for Monarch, Amazon, Walmart, or Costco
  help        Print this usage (also: -h, -help, --help)
  version     Print version, commit, and build date (also: -version, --version)

Status / History Flags:
  -provider name   Filter by provider (e.g. walmart, costco, amazon, target, homedepot)
  -status state    Filter history by status (success, pending, provisional, failed, skipped)
  -days int        Lookback window in days (status default 30, history default 0 = all time)
  -limit int       Maximum history rows to display (default 50, max 500)
  -search text     Filter history by order ID substring
  -json            Emit structured JSON output on stdout

Doctor Flags:
  -offline         Skip network calls; inspect config, SQLite, rules, and local credentials
  -json            Emit structured JSON report on stdout
  -timeout dur     Per-check timeout (default 15s)
  -providers list  Filter checks (e.g. monarch,costco,amazon:wife)
  -exclude list    Skip checks (e.g. walmart,amazon:old)

Serve / UI Flags:
  -host string     Host address to bind to (default "127.0.0.1"; overrides server.host)
  -port int        Port to listen on (default 8080; overrides server.port)
  -open            Open the local Web UI in the default browser once listening (default true on 'ui', false on 'serve'; loopback interactive sessions only)
  -allowed-origins list
                  Comma-separated CORS origins; replaces defaults, "" disables
  -allow-insecure-remote
                  Allow a non-loopback -host without ITEMIZE_API_TOKEN (unauthenticated)
  -verbose         Verbose output

Sync Flags:
  -dry-run         Preview without writing to Monarch (still records dry-run state and category cache in local SQLite)
  -days int        Number of days to look back (default 14, or per-provider config on 'sync')
  -max int         Maximum orders to process (default 0 = all)
  -force           Force reprocess already processed orders
  -no-cache        Bypass persistent item categorization cache for this run
  -interactive     Review each categorization before it is written (approve/edit/skip/quit)
  -review-low      Only review orders with a low-confidence LLM item (implies -interactive)
  -json            Emit structured JSON output on stdout
  -verbose         Verbose output
  -providers list  Filter targets on 'itemize sync' (e.g. costco,amazon:wife)
  -exclude list    Skip targets on 'itemize sync' (e.g. walmart)
  -fail-fast       Stop 'itemize sync' on first target error
  -order-id string Process only this specific order ID (amazon, target, homedepot, and costco warehouse receipts; not supported on walmart)
  -account string  Account name (amazon, target, and costco)
  -cookie-file string
                  Explicit cookie file (amazon and homedepot)
  -list-accounts   List saved accounts and exit (amazon and costco)

Advanced Amazon Authentication:
  -import-browser-profile string
                  Import Amazon cookies from an isolated non-default Chromium profile and exit (amazon only)
  -playwright-root string
                  Deprecated no-op (Playwright is no longer required)
  -headless        Run Amazon browser profile import headlessly
  -skip-auth-check Skip Amazon auth validation after importing cookies

`)
	if err != nil {
		return err
	}
	if err := writeEnvHelp(w); err != nil {
		return err
	}
	_, err = fmt.Fprint(w, `
Exit Codes:
  0   Clean success
  1   General, config, storage, partial target/order failure, or failed doctor check
  2   Invalid CLI flag or usage error
  3   Authentication failure (expired MONARCH_COOKIE or retailer session) on sync/learn/undo/owners
`)
	return err
}

// envHelp's %s is filled with the valid CATEGORIZER_PROVIDER values.
const envHelp = `Environment Variables:
  MONARCH_COOKIE               Monarch browser session cookie override (or run 'itemize connect monarch')
  OPENAI_API_KEY               OpenAI API key
  OPENAI_MODEL                 OpenAI-compatible model override (default gpt-6-luna; also sets the ollama/lmstudio model)
  OPENAI_DECISIONS_MODEL       Model override for CATEGORIZER_PROVIDER=openai-decisions
  OPENAI_BASE_URL              Custom OpenAI-compatible endpoint (e.g. http://localhost:11434/v1)
  CHATGPT_MODEL                Model override for CATEGORIZER_PROVIDER=chatgpt
  OPENROUTER_API_KEY           OpenRouter API key (or run 'itemize auth login openrouter')
  OPENROUTER_MODEL             OpenRouter model override (default openrouter/free)
  ANTHROPIC_API_KEY            Anthropic Claude API key
  ANTHROPIC_MODEL              Anthropic model override (default claude-haiku-4-5)
  GEMINI_API_KEY               Google AI Studio (Gemini) API key
  GEMINI_MODEL                 Gemini model override (default gemini-3.5-flash-lite)
  CATEGORIZER_PROVIDER         Force backend: %s
  CATEGORIZER_REVIEW_THRESHOLD Override low-confidence threshold in (0, 1]
  CATEGORIZER_EXPLICIT_REVIEW  Enable/disable explicit review choices ('true'/'false')
  CLAUDE_CLI_MODEL             Model override for CATEGORIZER_PROVIDER=claude-cli
  CLAUDE_CLI_BINARY            Custom binary path for CATEGORIZER_PROVIDER=claude-cli
  AGY_CLI_MODEL                Model override for CATEGORIZER_PROVIDER=agy-cli
  AGY_CLI_BINARY               Custom binary path for CATEGORIZER_PROVIDER=agy-cli
  ITEMIZE_DISABLE_KEYCHAIN     Set to 1 to skip OS keyring and use file credential store
  ITEMIZE_CREDENTIALS_FILE     Override fallback credentials file path (default ~/.itemize/credentials.json)
  ITEMIZE_AUTH_DIR             Override auth metadata directory (default ~/.itemize/auth)
  ITEMIZE_API_TOKEN            Bearer token for 'itemize serve' /api/* (required for non-loopback -host)
  ITEMIZE_API_ALLOWED_ORIGINS  Comma-separated CORS origins for 'itemize serve' (replaces defaults)
  ITEMIZE_NO_TELEMETRY         Set to 1 to disable anonymous usage telemetry

Provider-Specific Environment Variables:
  COSTCO_ACCOUNT_NAME        Costco account name (optional; omit for legacy ~/.costco/)
                             Run 'itemize connect costco -account <name>' first
  AMAZON_ACCOUNT_NAME        Amazon cookie account name (optional)
                             Run 'itemize connect amazon -account <name>' first
  AMAZON_COOKIE_FILE         Explicit amazon-go cookie file (optional)
  TARGET_ACCOUNT_NAME        Target session account name (optional, default 'default')
  ITEMIZE_TARGET_DIR         Where Target sessions are saved (default ~/.itemize/target)
  ITEMIZE_TARGET_DUMP_DIR    Save every Target API response here (for debugging)
  HOMEDEPOT_COOKIE_FILE      Home Depot cookie file (default ~/.homedepot-api/cookies.json)
`

// writeEnvHelp is the single copy of the environment-variable help, shared by
// PrintUsage and provider sync help (ParseSyncFlags).
func writeEnvHelp(w io.Writer) error {
	names := clients.BackendNames()
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "'" + name + "'"
	}
	_, err := fmt.Fprintf(w, envHelp, strings.Join(quoted, ", "))
	return err
}
