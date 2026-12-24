// Package testenv keeps tests away from the developer's live itemize state:
// saved logins, API keys, the OS keyring, the sync database, and every env var
// that points at them. Import it only from _test.go files. The domain layer
// reads no env and never needs it.
package testenv

import (
	"os"
	"path/filepath"
	"testing"
)

const (
	envHome            = "HOME"
	envUserProfile     = "USERPROFILE" // os.UserHomeDir reads it on Windows
	envDBPath          = "MONARCH_DB_PATH"
	envDisableKeychain = "ITEMIZE_DISABLE_KEYCHAIN"
)

// unsetVars are removed for the duration of a test. Path overrides fall back
// to a location under the isolated home (or, for HOMEDEPOT_COOKIE_FILE and
// ITEMIZE_TARGET_DUMP_DIR, to "not configured"); credentials and the vars
// that pick or tune a backend, model, binary or account fall back to none.
var unsetVars = []string{
	// Path overrides.
	"ITEMIZE_CREDENTIALS_FILE",
	"ITEMIZE_AUTH_DIR",
	"ITEMIZE_TARGET_DIR",
	"ITEMIZE_TARGET_DUMP_DIR",
	"ITEMIZE_OWNERS_FILE",
	"ITEMIZE_TELEMETRY_ID_FILE",
	"AMAZON_COOKIE_FILE",
	"HOMEDEPOT_COOKIE_FILE",
	"COSTCO_TEST_CONFIG_PATH", // read by costco-go

	// Credentials.
	"MONARCH_COOKIE",
	"ITEMIZE_API_TOKEN",
	"OPENAI_API_KEY",
	"OPENAI_APIKEY",
	"OPENROUTER_API_KEY",
	"ANTHROPIC_API_KEY",
	"CLAUDE_API_KEY",
	"GEMINI_API_KEY",

	// Backend, model, binary and account selection.
	"CATEGORIZER_PROVIDER",
	"CATEGORIZER_REVIEW_THRESHOLD",
	"CATEGORIZER_EXPLICIT_REVIEW",
	"OPENAI_BASE_URL",
	"OPENAI_MODEL",
	"OPENAI_DECISIONS_MODEL",
	"CHATGPT_MODEL",
	"OPENROUTER_MODEL",
	"ANTHROPIC_MODEL",
	"GEMINI_MODEL",
	"CLAUDE_CLI_BINARY",
	"CLAUDE_CLI_MODEL",
	"AGY_CLI_BINARY",
	"AGY_CLI_MODEL",
	"AMAZON_ACCOUNT_NAME",
	"TARGET_ACCOUNT_NAME",
	"COSTCO_ACCOUNT_NAME",
	"COSTCO_EMAIL",
	"ITEMIZE_TELEMETRY_DEV", // unset, dev builds send no telemetry
}

// Isolate makes the test process look like a fresh install whose home and
// working directories are empty temp dirs, so code under test can neither
// read nor overwrite the developer's real logins or data:
//
//   - HOME and USERPROFILE point at a new t.TempDir(), which Isolate returns.
//     Every default location (~/.itemize, ~/.walmart-api, ~/.costco, the
//     credentials file, Amazon and Target sessions) resolves inside it.
//   - The working directory moves to another empty t.TempDir(), so
//     config.LoadOrEnv finds no ./config.yaml (whose values would beat every
//     env var below) and relative paths cannot reach the checkout. Build any
//     relative testdata path before calling Isolate, or make it absolute.
//   - MONARCH_DB_PATH points at a not-yet-created file in a third temp dir so
//     tests never touch ~/.itemize/monarch_sync.db or any legacy ./monarch_sync.db.
//   - ITEMIZE_DISABLE_KEYCHAIN=1 keeps the OS keyring out of reach.
//   - Path overrides, credentials and backend/account selectors are unset.
//
// Call it first; set any env the test itself needs afterwards. Every change
// is restored when the test ends. Like t.Setenv and t.Chdir, it panics in
// parallel tests.
func Isolate(t testing.TB) string {
	t.Helper()

	home := t.TempDir()
	t.Chdir(t.TempDir())
	t.Setenv(envHome, home)
	t.Setenv(envUserProfile, home)
	t.Setenv(envDBPath, filepath.Join(t.TempDir(), "monarch_sync.db"))
	t.Setenv(envDisableKeychain, "1")

	for _, name := range unsetVars {
		t.Setenv(name, "") // registers the restore of the original value
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("testenv: unset %s: %v", name, err)
		}
	}
	return home
}
