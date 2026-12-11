package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// credentialEnvVars are the environment variables config.LoadFromEnv reads.
// A developer who runs `go test ./...` with real values exported (API keys,
// session cookies, account names, even a database path) would otherwise have
// them leak into tests that build config from the environment, making
// results depend on the shell (doctor checks flip from OK to Warn or report
// a different provider count) and putting tests one step away from live
// calls.
var credentialEnvVars = []string{
	"MONARCH_COOKIE", "MONARCH_DB_PATH",
	"MONARCH_SYNC_TAG", "MONARCH_SYNC_TAG_COLOR",
	"MONARCH_REVIEW_LOW_CONFIDENCE", "MONARCH_INCLUDE_ORDER_LINKS",
	"AMAZON_ACCOUNT_NAME", "AMAZON_COOKIE_FILE", "AMAZON_LOOKBACK_DAYS", "AMAZON_MAX_ORDERS",
	"COSTCO_LOOKBACK_DAYS", "COSTCO_MAX_ORDERS",
	"TARGET_ACCOUNT_NAME", "TARGET_LOOKBACK_DAYS", "TARGET_MAX_ORDERS",
	"WALMART_LOOKBACK_DAYS", "WALMART_MAX_ORDERS",
	"HOMEDEPOT_COOKIE_FILE", "HOMEDEPOT_LOOKBACK_DAYS", "HOMEDEPOT_MAX_ORDERS",
	"OPENAI_API_KEY", "OPENAI_APIKEY", "OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_DECISIONS_MODEL",
	"CHATGPT_MODEL",
	"OPENROUTER_API_KEY", "OPENROUTER_MODEL",
	"ANTHROPIC_API_KEY", "CLAUDE_API_KEY", "ANTHROPIC_MODEL",
	"GEMINI_API_KEY", "GEMINI_MODEL",
	"CATEGORIZER_PROVIDER", "CATEGORIZER_REVIEW_THRESHOLD", "CATEGORIZER_EXPLICIT_REVIEW",
	"CLAUDE_CLI_BINARY", "CLAUDE_CLI_MODEL",
	"LOG_LEVEL", "LOG_FORMAT",
}

// TestMain isolates the whole internal/cli package from the developer's
// credentials before any test runs: the variables above are unset, the OS
// keychain is disabled, and the credential file and auth directory point at
// an empty temp dir. Tests that need a value still set it with t.Setenv.
func TestMain(m *testing.M) {
	os.Exit(runIsolatedFromCredentials(m))
}

func runIsolatedFromCredentials(m *testing.M) int {
	for _, k := range credentialEnvVars {
		if err := os.Unsetenv(k); err != nil {
			fmt.Fprintf(os.Stderr, "unset %s: %v\n", k, err)
			return 1
		}
	}

	dir, err := os.MkdirTemp("", "itemize-cli-test-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temp dir: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()

	for k, v := range map[string]string{
		"ITEMIZE_DISABLE_KEYCHAIN": "1",
		"ITEMIZE_CREDENTIALS_FILE": filepath.Join(dir, "nonexistent-credentials.json"),
		"ITEMIZE_AUTH_DIR":         filepath.Join(dir, "auth"),
	} {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintf(os.Stderr, "set %s: %v\n", k, err)
			return 1
		}
	}

	return m.Run()
}
