package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// credentialEnvVars are the LLM and Monarch credential variables that
// config.LoadFromEnv and the categorizer backends read. TestMain clears them
// so the suite behaves the same whether or not the developer running
// `go test ./...` has real keys exported in their shell.
var credentialEnvVars = []string{
	"OPENAI_API_KEY", "OPENAI_APIKEY", "OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_DECISIONS_MODEL",
	"CHATGPT_MODEL",
	"OPENROUTER_API_KEY", "OPENROUTER_MODEL",
	"ANTHROPIC_API_KEY", "CLAUDE_API_KEY", "ANTHROPIC_MODEL",
	"GEMINI_API_KEY", "GEMINI_MODEL",
	"CATEGORIZER_PROVIDER", "CATEGORIZER_REVIEW_THRESHOLD", "CATEGORIZER_EXPLICIT_REVIEW",
	"CLAUDE_CLI_BINARY", "CLAUDE_CLI_MODEL",
	"MONARCH_COOKIE",
}

func TestMain(m *testing.M) {
	os.Exit(runIsolatedFromCredentials(m))
}

// runIsolatedFromCredentials runs the package's tests with the credential
// variables above unset, and with the OS keychain and the credentials file
// pointed away from the developer's real stores. Individual tests still use
// t.Setenv to opt in to the values they need.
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
