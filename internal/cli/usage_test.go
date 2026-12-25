package cli

import (
	"bytes"
	"errors"
	"flag"
	"strings"
	"testing"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression for #254: provider help (`itemize walmart -h`) kept its own copy of
// the environment-variable reference, which drifted from `itemize -h`.
func TestEnvHelp_SharedBetweenTopLevelAndProviderHelp(t *testing.T) {
	var top bytes.Buffer
	require.NoError(t, PrintUsage(&top))

	var provider bytes.Buffer
	_, err := ParseSyncFlags("walmart", []string{"-h"}, &provider)
	require.True(t, errors.Is(err, flag.ErrHelp), "want flag.ErrHelp, got %v", err)

	_, providerEnv, found := strings.Cut(provider.String(), "\nEnvironment Variables:\n")
	require.True(t, found, "provider help has no environment section:\n%s", provider.String())
	assert.Contains(t, top.String(), "\nEnvironment Variables:\n"+providerEnv,
		"provider help environment section must match top-level help")

	for name, out := range map[string]string{"top-level": top.String(), "provider": provider.String()} {
		t.Run(name, func(t *testing.T) {
			line := lineContaining(t, out, "  CATEGORIZER_PROVIDER ")
			for _, backend := range clients.BackendNames() {
				assert.Contains(t, line, "'"+backend+"'", "CATEGORIZER_PROVIDER help is missing a backend")
			}
			for _, want := range []string{
				"ITEMIZE_DISABLE_KEYCHAIN", "ITEMIZE_CREDENTIALS_FILE", "ITEMIZE_AUTH_DIR",
				"TARGET_ACCOUNT_NAME", "ITEMIZE_TARGET_DIR", "ITEMIZE_TARGET_DUMP_DIR",
				"OPENAI_MODEL ", "ANTHROPIC_MODEL", "HOMEDEPOT_COOKIE_FILE",
				"Run 'itemize connect amazon -account <name>' first",
			} {
				assert.Contains(t, out, want)
			}
			assert.NotContains(t, out, "Run 'itemize amazon setup")
		})
	}
}

func TestCookieFileHelp_ConsistentAcrossTopLevelProviderAndAmazonHelp(t *testing.T) {
	var top bytes.Buffer
	require.NoError(t, PrintUsage(&top))

	topDesc := flagBlock(t, top.String(), "-cookie-file")
	assert.Contains(t, strings.ToLower(topDesc), "amazon")
	assert.Contains(t, strings.ToLower(topDesc), "homedepot")
	assert.NotContains(t, strings.ToLower(topDesc), "amazon only")

	var hd bytes.Buffer
	_, err := ParseSyncFlags("homedepot", []string{"-h"}, &hd)
	require.True(t, errors.Is(err, flag.ErrHelp), "want flag.ErrHelp, got %v", err)
	hdDesc := flagBlock(t, hd.String(), "-cookie-file")
	assert.Contains(t, strings.ToLower(hdDesc), "amazon")
	assert.Contains(t, strings.ToLower(hdDesc), "homedepot")

	var amazon bytes.Buffer
	PrintAmazonUsage(&amazon)
	amazonDesc := flagBlock(t, amazon.String(), "-cookie-file")
	assert.Contains(t, strings.ToLower(amazonDesc), "amazon")
	assert.NotContains(t, strings.ToLower(amazonDesc), "home depot")
	assert.NotContains(t, strings.ToLower(amazonDesc), "homedepot")
}

// flagBlock returns the line introducing flagName together with any indented
// continuation lines that belong to its description.
func flagBlock(t *testing.T, help, flagName string) string {
	t.Helper()
	lines := strings.Split(help, "\n")
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, flagName+" ") || trimmed == flagName {
			indent := len(line) - len(trimmed)
			block := []string{line}
			for j := i + 1; j < len(lines); j++ {
				next := lines[j]
				nextTrimmed := strings.TrimLeft(next, " \t")
				if nextTrimmed == "" || strings.HasPrefix(nextTrimmed, "-") {
					break
				}
				if len(next)-len(nextTrimmed) <= indent {
					break
				}
				block = append(block, next)
			}
			return strings.Join(block, "\n")
		}
	}
	t.Fatalf("no flag entry for %q in help output:\n%s", flagName, help)
	return ""
}

func lineContaining(t *testing.T, s, substr string) string {
	t.Helper()
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, substr) {
			return line
		}
	}
	t.Fatalf("no line contains %q", substr)
	return ""
}
