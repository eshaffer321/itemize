package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	targetgo "github.com/daslicious/target-go"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDoctorFlags(t *testing.T) {
	flags, err := ParseDoctorFlags([]string{"-offline", "-json", "-timeout", "5s", "-providers", "monarch,target:default"}, nil)
	require.NoError(t, err)
	assert.True(t, flags.Offline)
	assert.True(t, flags.JSON)
	assert.Equal(t, 5*time.Second, flags.Timeout)
	assert.Equal(t, "monarch,target:default", flags.Providers)

	_, err = ParseDoctorFlags([]string{"extra"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected positional arguments")
}

func TestRenderDoctorReport_HumanReadableAndNoANSIOnBuffer(t *testing.T) {
	report := doctor.Report{
		Timeout: "15s",
		Checks: []doctor.CheckResult{
			{Group: doctor.GroupCore, Key: "storage", Name: "Storage", Status: doctor.StatusOK, Detail: "monarch_sync.db · 39 cached items"},
			{Group: doctor.GroupCore, Key: "monarch", Name: "Monarch", Status: doctor.StatusOK, Detail: "46 categories (33 eligible)"},
			{Group: doctor.GroupProviders, Key: "walmart", Name: "Walmart", Status: doctor.StatusSkip, Detail: "not configured (~/.walmart-api/cookies.json not found)"},
			{Group: doctor.GroupProviders, Key: "amazon:wife", Name: "Amazon (wife)", Status: doctor.StatusFail, Detail: "cookies expired", Fix: "itemize amazon setup -account wife"},
			{Group: doctor.GroupProviders, Key: "target:default", Name: "Target (default)", Status: doctor.StatusWarn, Detail: "access token expired 2h ago", Fix: "itemize target refresh -account default"},
		},
		Summary: doctor.Summary{OK: 2, Warn: 1, Failed: 1, Skipped: 1},
	}

	var buf bytes.Buffer
	RenderDoctorReport(&buf, report)
	got := buf.String()

	assert.Contains(t, got, "itemize doctor (timeout: 15s)")
	assert.Contains(t, got, "Core\n")
	assert.Contains(t, got, "✓ Storage")
	assert.Contains(t, got, "Providers\n")
	assert.Contains(t, got, "- Walmart")
	assert.Contains(t, got, "✗ Amazon (wife)")
	assert.Contains(t, got, "Fix: itemize amazon setup -account wife")
	assert.Contains(t, got, "! Target (default)")
	assert.Contains(t, got, "Fix: itemize target refresh -account default")
	assert.Contains(t, got, "Summary: 2 ok · 1 warn · 1 failed · 1 skipped")
	assert.NotContains(t, got, "\033[", "non-TTY buffer must not contain ANSI escape codes")
}

func TestRunDoctorCommand_OfflineAndJSONAndNeverRotatesExpiredTargetToken(t *testing.T) {
	tmpDir := t.TempDir()
	home := filepath.Join(tmpDir, "home")
	targetDir := filepath.Join(tmpDir, "target")
	costcoDir := filepath.Join(tmpDir, "costco")
	dbPath := filepath.Join(tmpDir, "test.db")

	t.Setenv("HOME", home)
	t.Setenv("ITEMIZE_TARGET_DIR", targetDir)
	t.Setenv("COSTCO_TEST_CONFIG_PATH", costcoDir)
	t.Setenv("COSTCO_EMAIL", "")

	// Save an EXPIRED Target access token and verify doctor reports WARN without rotating or sleeping!
	exp := time.Now().Add(-2 * time.Hour)
	originalRefresh := "TGT.do-not-rotate"
	sess := &targetgo.Session{Cookie: "accessToken=" + cliTestJWT("1000", exp) + "; refreshToken=" + originalRefresh}
	require.NoError(t, targetgo.SaveSession(filepath.Join(targetDir, "session-default.json"), sess))

	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
		Monarch: config.MonarchConfig{Cookie: "sessionid=abc; csrftoken=def"},
		OpenAI:  config.OpenAIConfig{APIKey: "sk-test", Model: "gpt-6-luna"},
	}

	// 1. Live Target check on expired token must NOT sleep or hit network — reports WARN immediately
	outcome := checkTargetDoctor(context.Background(), targets.Target{
		Provider:    targets.ProviderTarget,
		Account:     "default",
		DisplayName: "Target (default)",
		Configured:  true,
	}, false, nil)
	assert.Equal(t, doctor.StatusWarn, outcome.Status)
	assert.Contains(t, outcome.Detail, "access token expired")
	assert.Equal(t, "itemize target refresh -account default", outcome.Fix)

	// Confirm refresh token on disk is untouched
	reopened, _, err := OpenTargetSession("default", nil)
	require.NoError(t, err)
	assert.Contains(t, reopened.Session().Cookie, originalRefresh)

	// 2. Full RunDoctorCommand in -offline -json mode
	var out bytes.Buffer
	report, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
		Offline: true,
		JSON:    true,
		Timeout: 5 * time.Second,
	}, nil, &out)
	require.NoError(t, err)
	assert.False(t, report.HasFailures())

	var decoded doctor.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.True(t, decoded.Offline)
	assert.Equal(t, 3, decoded.Summary.OK)      // Storage, Monarch, Categorizer
	assert.Equal(t, 1, decoded.Summary.Warn)    // Target (default) expired access token
	assert.Equal(t, 3, decoded.Summary.Skipped) // Costco, Walmart, Amazon not configured
	assert.Equal(t, 0, decoded.Summary.Failed)

	// 3. Seed a stale unmatched order in SQLite and verify offline doctor warns on Storage!
	st, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	require.NoError(t, st.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     "STALE-WMT-99",
		Provider:    "walmart",
		OrderDate:   time.Now().UTC().AddDate(0, 0, -18),
		OrderTotal:  84.19,
		Reason:      "no matching transaction found",
		FirstSeenAt: time.Now().UTC(),
		LastSeenAt:  time.Now().UTC(),
	}))
	require.NoError(t, st.Close())

	out.Reset()
	report2, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
		Offline:   true,
		Providers: "storage",
		Timeout:   5 * time.Second,
	}, nil, &out)
	require.NoError(t, err)
	assert.False(t, report2.HasFailures())
	assert.Equal(t, 1, report2.Summary.Warn)
	assert.Contains(t, out.String(), "1 stale unmatched order")
	assert.Contains(t, out.String(), "itemize unmatched")
}
