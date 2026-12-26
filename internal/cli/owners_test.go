package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testOwnersHousehold() *monarch.Household {
	return &monarch.Household{
		ID:   "hh-1",
		Name: "Shaffer Household",
		Users: []*monarch.HouseholdUser{
			{ID: "u-1", Name: "Erick Shaffer", DisplayName: "Erick", Email: "erick@example.com"},
			{ID: "u-2", Name: "jane@example.com", DisplayName: "jane@example.com", Email: "jane@example.com"},
		},
	}
}

func testOwnersDeps(cfg *config.Config, ownersPath string) OwnersDeps {
	return OwnersDeps{
		OwnersPath: ownersPath,
		Config:     cfg,
		GetHousehold: func(context.Context, *config.Config) (*monarch.Household, error) {
			return testOwnersHousehold(), nil
		},
		Discover: func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{
				CostcoAccounts: []string{""},
				AmazonAccounts: []string{"", "default", "personal", "wife"},
			}, nil
		},
		IsTerminal: func(io.Reader) bool { return false },
	}
}

func TestRunOwnersList(t *testing.T) {
	cfg := &config.Config{
		Providers: config.ProvidersConfig{
			Amazon: config.AmazonConfig{
				AccountOwners: map[string]string{
					"personal": "Erick",
					"wife":     "TypoName",
				},
			},
		},
	}
	var out bytes.Buffer
	err := RunOwnersCommand(context.Background(), testOwnersDeps(cfg, "config.yaml"), nil, strings.NewReader(""), &out)
	require.NoError(t, err)

	txt := out.String()
	assert.Contains(t, txt, "Monarch Household: Shaffer Household")
	assert.Contains(t, txt, "[1] Erick (erick@example.com)")
	assert.Contains(t, txt, "[2] jane@example.com")
	assert.Contains(t, txt, "[3] Shared")
	assert.Contains(t, txt, "costco")
	assert.Contains(t, txt, "unset")
	assert.Contains(t, txt, "amazon:personal")
	assert.Contains(t, txt, "ok")
	assert.Contains(t, txt, "amazon:wife")
	assert.Contains(t, txt, "invalid")
	assert.Equal(t, 1, strings.Count(txt, "amazon:default"), "empty and explicit default Amazon accounts must deduplicate to one row")
	assert.Contains(t, txt, "Amazon (default)")
	assert.NotContains(t, txt, "Amazon (cookies.json)")
}

func TestRunOwnersSet_NonInteractiveAndClear(t *testing.T) {
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")
	initial := `# User owners
providers:
  costco:
    enabled: true
  amazon:
    enabled: true
`
	require.NoError(t, os.WriteFile(ownersPath, []byte(initial), 0600))

	// Direct set with email resolves to canonical config value
	var out bytes.Buffer
	deps := testOwnersDeps(nil, ownersPath)
	err := RunOwnersCommand(context.Background(), deps, []string{"set", "-file", ownersPath, "amazon:wife", "jane@example.com"}, strings.NewReader(""), &out)
	require.NoError(t, err)
	assert.Contains(t, out.String(), "Saved amazon:wife -> jane@example.com")

	// Direct set Shared
	out.Reset()
	err = RunOwnersCommand(context.Background(), deps, []string{"set", "-file", ownersPath, "costco", "shared"}, strings.NewReader(""), &out)
	require.NoError(t, err)
	assert.Contains(t, out.String(), "Saved costco -> Shared")

	// Verify saved YAML preserves comments
	raw, err := os.ReadFile(ownersPath)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "# User owners")

	loaded := &config.Config{}
	require.NoError(t, config.MergeOwnersFromFile(loaded, ownersPath))
	assert.Equal(t, "jane@example.com", loaded.ResolveTargetOwner("amazon", "wife", false))
	assert.Equal(t, "Shared", loaded.ResolveTargetOwner("costco", "", false))

	// Blank owner fails fast as a usage error without calling Monarch.
	getHouseholdCalls := 0
	noNetDeps := testOwnersDeps(nil, ownersPath)
	noNetDeps.GetHousehold = func(context.Context, *config.Config) (*monarch.Household, error) {
		getHouseholdCalls++
		return nil, assert.AnError
	}
	err = RunOwnersCommand(context.Background(), noNetDeps, []string{"set", "-file", ownersPath, "walmart", "   "}, strings.NewReader(""), &out)
	require.Error(t, err)
	assert.True(t, isUsageError(err), "blank owner must be classified as usage error")
	assert.Equal(t, 0, getHouseholdCalls, "blank owner must fail before calling Monarch")

	// Unknown owner fails cleanly without modifying file
	err = RunOwnersCommand(context.Background(), deps, []string{"set", "-file", ownersPath, "amazon:personal", "Nobody"}, strings.NewReader(""), &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown Monarch owner "Nobody"`)

	// Clear removes mapping
	out.Reset()
	err = RunOwnersCommand(context.Background(), deps, []string{"clear", "-file", ownersPath, "amazon:wife"}, strings.NewReader(""), &out)
	require.NoError(t, err)
	assert.Contains(t, out.String(), "Cleared owner for amazon:wife")

	loadedAfterClear := &config.Config{}
	require.NoError(t, config.MergeOwnersFromFile(loadedAfterClear, ownersPath))
	assert.Equal(t, "", loadedAfterClear.ResolveTargetOwner("amazon", "wife", false))
	assert.Equal(t, "Shared", loadedAfterClear.ResolveTargetOwner("costco", "", false))
}

func TestRunOwnersSet_InteractiveWizardAndNonTTY(t *testing.T) {
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")
	require.NoError(t, os.WriteFile(ownersPath, []byte("providers:\n  costco:\n    owner: \"Erick\"\n"), 0600))

	// Non-TTY fails fast
	deps := testOwnersDeps(nil, ownersPath)
	var out bytes.Buffer
	err := RunOwnersCommand(context.Background(), deps, []string{"set", "-file", ownersPath}, strings.NewReader(""), &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a terminal")

	// Interactive wizard:
	// targets in order: Costco (default), Amazon (default), Amazon (personal), Amazon (wife), Costco (default fallback)
	// input: "0\n" (unset costco:default), "\n" (keep amazon:default), "\n" (keep amazon:personal), "2\n" (set amazon:wife to jane), "0\n" (unset costco fallback)
	deps.IsTerminal = func(io.Reader) bool { return true }
	out.Reset()
	err = RunOwnersCommand(context.Background(), deps, []string{"set", "-file", ownersPath}, strings.NewReader("0\n\n\n2\n0\n"), &out)
	require.NoError(t, err)
	assert.Contains(t, out.String(), "Saved to "+ownersPath)
	assert.Contains(t, out.String(), "costco -> unset")
	assert.Contains(t, out.String(), "amazon:wife -> jane@example.com")

	loaded := &config.Config{}
	require.NoError(t, config.MergeOwnersFromFile(loaded, ownersPath))
	assert.Equal(t, "", loaded.ResolveTargetOwner("costco", "", false))
	assert.Equal(t, "", loaded.ResolveTargetOwner("amazon", "personal", false))
	assert.Equal(t, "jane@example.com", loaded.ResolveTargetOwner("amazon", "wife", false))

	// Quit aborts without saving
	out.Reset()
	err = RunOwnersCommand(context.Background(), deps, []string{"set", "-file", ownersPath}, strings.NewReader("1\nq\n"), &out)
	require.NoError(t, err)
	assert.Contains(t, out.String(), "Aborted; nothing saved.")

	loadedAfterQuit := &config.Config{}
	require.FileExists(t, ownersPath)
	require.NoError(t, config.MergeOwnersFromFile(loadedAfterQuit, ownersPath))
	assert.Equal(t, "", loadedAfterQuit.ResolveTargetOwner("costco", "", false), "quit must not save earlier prompt selections")
	assert.Equal(t, "jane@example.com", loadedAfterQuit.ResolveTargetOwner("amazon", "wife", false), "quit must preserve previously saved owners")
}

func TestRunOwnersList_DefaultPathLoadWarning(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	badOwners := filepath.Join(dir, "owners.yaml")
	require.NoError(t, os.WriteFile(badOwners, []byte("providers:\n  amazon: [unclosed\n"), 0600))
	t.Setenv("ITEMIZE_OWNERS_FILE", badOwners)

	deps := testOwnersDeps(nil, badOwners)
	var out bytes.Buffer
	err := RunOwnersCommand(context.Background(), deps, nil, strings.NewReader(""), &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse owners file")
}
