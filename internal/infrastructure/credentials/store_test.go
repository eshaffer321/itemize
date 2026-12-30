package credentials

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStore_KeyringSuccess_NoFallbackFileCreated(t *testing.T) {
	kr := NewMemoryKeyring()
	fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
	var warnBuf bytes.Buffer

	store := NewStore(StoreOptions{
		Keyring:    kr,
		FilePath:   fallbackPath,
		WarnWriter: &warnBuf,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		GOOS:       "darwin",
	})

	ctx := t.Context()
	info := store.Info(ctx)
	assert.Equal(t, BackendKeyring, info.Backend)
	assert.Empty(t, info.Path)
	assert.Equal(t, BackendKeyring, store.BackendName())

	rec := Record{
		Provider:     ProviderOpenAI,
		Kind:         KindAPIKey,
		APIKey:       "sk-live-secret-123456",
		AccessToken:  "access-secret-abcdef",
		RefreshToken: "refresh-secret-zyxwvu",
		Model:        "gpt-6-luna",
		Scopes:       []string{"read", "write"},
		ExpiresAt:    time.Now().Add(time.Hour),
	}
	require.NoError(t, store.SetActiveRecord(ctx, rec))

	// Fallback file must not be created when keyring succeeds.
	_, statErr := os.Stat(fallbackPath)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
	assert.Empty(t, warnBuf.String())

	got, err := store.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-live-secret-123456", got.APIKey)

	active, err := store.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderOpenAI, active)

	// List must redact all secrets.
	list, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, ProviderOpenAI, list[0].Provider)
	assert.True(t, list[0].HasSecret)
	assert.False(t, list[0].Expired)

	rawJSON, err := json.Marshal(list)
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), "sk-live-secret-123456")
	assert.NotContains(t, string(rawJSON), "access-secret-abcdef")
	assert.NotContains(t, string(rawJSON), "refresh-secret-zyxwvu")

	// Delete removes record and clears active pointer.
	require.NoError(t, store.Delete(ctx, ProviderOpenAI))
	_, err = store.Get(ctx, ProviderOpenAI)
	assert.ErrorIs(t, err, ErrNotFound)
	active, err = store.GetActive(ctx)
	require.NoError(t, err)
	assert.Empty(t, active)
}

func TestStore_KeyringErrorTriggersFileFallbackWithOneTimeWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 0600 file fallback is unsupported on Windows")
	}

	kr := NewMemoryKeyring()
	kr.SetGetErr(errors.New("dbus: Secret Service unavailable"))
	kr.SetSetErr(errors.New("dbus: Secret Service unavailable"))
	kr.SetDeleteErr(errors.New("dbus: Secret Service unavailable"))

	fallbackPath := filepath.Join(t.TempDir(), ".itemize", "credentials.json")
	var warnBuf bytes.Buffer
	var logBuf bytes.Buffer

	store := NewStore(StoreOptions{
		Keyring:    kr,
		FilePath:   fallbackPath,
		WarnWriter: &warnBuf,
		Logger:     slog.New(slog.NewTextHandler(&logBuf, nil)),
		GOOS:       "linux",
	})

	ctx := t.Context()

	// Read-only Info() reports "file" + path without emitting write warning.
	info := store.Info(ctx)
	assert.Equal(t, BackendFile, info.Backend)
	assert.Equal(t, fallbackPath, info.Path)
	assert.Empty(t, warnBuf.String())

	// Read-only List/Get also do not emit write warning.
	items, err := store.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Empty(t, warnBuf.String())

	// First write triggers fallback + one-time warning naming exact file path.
	require.NoError(t, store.Set(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-secret-one",
	}))
	firstWarn := warnBuf.String()
	assert.Contains(t, firstWarn, fallbackPath)
	assert.NotContains(t, firstWarn, "sk-secret-one")
	assert.NotContains(t, logBuf.String(), "sk-secret-one")

	// Second write must NOT repeat the warning.
	warnBuf.Reset()
	require.NoError(t, store.Set(ctx, Record{
		Provider: ProviderAnthropic,
		Kind:     KindAPIKey,
		APIKey:   "sk-ant-secret-two",
	}))
	assert.Empty(t, warnBuf.String())

	// File has 0600 permissions.
	st, err := os.Stat(fallbackPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())

	// Status/BackendName reflect file store.
	assert.Equal(t, BackendFile, store.BackendName())
	info = store.Info(ctx)
	assert.Equal(t, BackendFile, info.Backend)
	assert.Equal(t, fallbackPath, info.Path)

	got, err := store.Get(ctx, ProviderAnthropic)
	require.NoError(t, err)
	assert.Equal(t, "sk-ant-secret-two", got.APIKey)
}

func TestStore_KeyringErrorOnWindowsDoesNotFallbackToFile(t *testing.T) {
	kr := NewMemoryKeyring()
	kr.SetGetErr(errors.New("cred manager unavailable"))
	kr.SetSetErr(errors.New("cred manager unavailable"))

	fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
	var warnBuf bytes.Buffer

	store := NewStore(StoreOptions{
		Keyring:    kr,
		FilePath:   fallbackPath,
		WarnWriter: &warnBuf,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		GOOS:       "windows",
	})

	err := store.Set(t.Context(), Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-secret",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrWindowsFileFallbackUnsupported)
	_, statErr := os.Stat(fallbackPath)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestStore_RedactionExpiredFlag(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	rec := Record{
		Provider:    ProviderChatGPT,
		Kind:        KindOAuthPKCE,
		AccessToken: "jwt-token-secret",
		ExpiresAt:   now.Add(-time.Minute),
	}
	redacted := rec.Redacted(now)
	assert.True(t, redacted.HasSecret)
	assert.True(t, redacted.Expired)
	assert.Equal(t, ProviderChatGPT, redacted.Provider)

	noExpiry := Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-1"}
	b, err := json.Marshal(noExpiry.Redacted(now))
	require.NoError(t, err)
	assert.NotContains(t, string(b), "expires_at")
}

func TestDefaultStore_EnvOverridesAndProcessOnceWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file fallback is unsupported on Windows")
	}
	credPath := filepath.Join(t.TempDir(), "creds.json")
	t.Setenv("ITEMIZE_CREDENTIALS_FILE", credPath)
	t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")

	origStderr := os.Stderr
	r, w, pipeErr := os.Pipe()
	require.NoError(t, pipeErr)
	os.Stderr = w
	defer func() {
		os.Stderr = origStderr
		_ = w.Close()
		_ = r.Close()
	}()

	store1 := DefaultStore(nil)
	store2 := DefaultStore(nil)
	ctx := t.Context()
	info := store1.Info(ctx)
	assert.Equal(t, BackendFile, info.Backend)
	assert.Equal(t, credPath, info.Path)

	require.NoError(t, store1.Set(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-env-file",
	}))
	require.NoError(t, store2.Set(ctx, Record{
		Provider: ProviderAnthropic,
		Kind:     KindAPIKey,
		APIKey:   "sk-ant-env-file",
	}))

	_ = w.Close()
	os.Stderr = origStderr
	warnBytes, readErr := io.ReadAll(r)
	require.NoError(t, readErr)
	warnOut := string(warnBytes)
	assert.Contains(t, warnOut, credPath)
	assert.Equal(t, 1, strings.Count(warnOut, "Warning: system keyring unavailable"), "two DefaultStore instances sharing path must warn only once per process")

	require.NoError(t, store1.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-env-file",
	}))

	got, err := store1.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-env-file", got.APIKey)

	list, err := store1.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, ProviderAnthropic, list[0].Provider)
	assert.Equal(t, ProviderOpenAI, list[1].Provider)

	active, err := store1.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderOpenAI, active)

	require.NoError(t, store1.Delete(ctx, ProviderOpenAI))
	_, err = store1.Get(ctx, ProviderOpenAI)
	assert.ErrorIs(t, err, ErrNotFound)

	// Setting only ITEMIZE_CREDENTIALS_FILE (without ITEMIZE_DISABLE_KEYCHAIN) forces file-direct mode
	// independently of ambient keyring health.
	fileOnlyPath := filepath.Join(t.TempDir(), "explicit-file-only.json")
	t.Setenv(EnvCredentialsFile, fileOnlyPath)
	t.Setenv(EnvDisableKeychain, "")
	fileOnlyStore := DefaultStore(nil)
	fileOnlyFB, ok := fileOnlyStore.(*fallbackStore)
	require.True(t, ok)
	assert.True(t, fileOnlyFB.forceFile)
	assert.Equal(t, BackendFile, fileOnlyStore.Info(ctx).Backend)
	assert.Equal(t, fileOnlyPath, fileOnlyStore.Info(ctx).Path)

	// Healthy keyring must be bypassed completely when ForceFile is enabled.
	healthyKR := NewMemoryKeyring()
	forcedFilePath := filepath.Join(t.TempDir(), "forced-file-override.json")
	forcedStore := NewStore(StoreOptions{
		Keyring:    healthyKR,
		FilePath:   forcedFilePath,
		ForceFile:  true,
		WarnWriter: io.Discard,
		GOOS:       "linux",
	})
	require.NoError(t, forcedStore.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-file-only"}))
	_, krErr := healthyKR.Get(ServiceName, providerKeyringUser(ProviderOpenAI))
	assert.ErrorIs(t, krErr, ErrKeyringNotFound)
}

func TestStore_FallbackDeleteAndSetActiveRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file fallback is unsupported on Windows")
	}

	kr := NewMemoryKeyring()
	kr.SetGetErr(errors.New("keyring offline"))
	kr.SetSetErr(errors.New("keyring offline"))

	fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
	var warnBuf bytes.Buffer
	store := NewStore(StoreOptions{
		Keyring:    kr,
		FilePath:   fallbackPath,
		WarnWriter: &warnBuf,
		GOOS:       "linux",
	})

	ctx := t.Context()
	require.NoError(t, store.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-1",
	}))
	active, err := store.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderOpenAI, active)

	warnBuf.Reset()
	// Confirmed absent from keyring (Get returns ErrKeyringNotFound): file deletion succeeds.
	kr.SetGetErr(nil)
	kr.SetDeleteErr(errors.New("delete unsupported"))
	require.NoError(t, store.Delete(ctx, ProviderOpenAI))
	assert.Empty(t, warnBuf.String(), "Delete must not emit write warning")
	active, err = store.GetActive(ctx)
	require.NoError(t, err)
	assert.Empty(t, active)

	// Empty provider errors on Set, returns ErrNotFound on Get, no-op on Delete.
	assert.Error(t, store.Set(ctx, Record{Kind: KindAPIKey, APIKey: "x"}))
	_, err = store.Get(ctx, "")
	assert.ErrorIs(t, err, ErrNotFound)
	assert.NoError(t, store.Delete(ctx, ""))
}

func TestMemoryKeyring_NotFoundAndDelete(t *testing.T) {
	kr := NewMemoryKeyring()
	_, err := kr.Get(ServiceName, "missing")
	assert.ErrorIs(t, err, ErrKeyringNotFound)
	err = kr.Delete(ServiceName, "missing")
	assert.ErrorIs(t, err, ErrKeyringNotFound)

	require.NoError(t, kr.Set(ServiceName, "u1", "s1"))
	require.NoError(t, kr.Delete(ServiceName, "u1"))
	_, err = kr.Get(ServiceName, "u1")
	assert.ErrorIs(t, err, ErrKeyringNotFound)
}

func TestStore_UpdateExistingKeyringRecordAndMultiProvider(t *testing.T) {
	kr := NewMemoryKeyring()
	store := NewStore(StoreOptions{
		Keyring:  kr,
		FilePath: filepath.Join(t.TempDir(), "creds.json"),
		GOOS:     "darwin",
	})
	ctx := t.Context()
	require.NoError(t, store.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "k1"}))
	require.NoError(t, store.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "k2"}))
	require.NoError(t, store.Set(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "a1"}))
	got, err := store.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "k2", got.APIKey)

	list, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, ProviderAnthropic, list[0].Provider)
	assert.Equal(t, ProviderOpenAI, list[1].Provider)
}

func TestStore_ConcurrentStoresShareIndexAndActiveSafely(t *testing.T) {
	kr := NewMemoryKeyring()
	fallback := filepath.Join(t.TempDir(), "creds.json")
	s1 := NewStore(StoreOptions{Keyring: kr, FilePath: fallback, GOOS: "darwin"})
	s2 := NewStore(StoreOptions{Keyring: kr, FilePath: fallback, GOOS: "darwin"})

	ctx := t.Context()
	errs := make(chan error, 3)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		errs <- s1.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "k-open"})
	}()
	go func() {
		defer wg.Done()
		errs <- s2.Set(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "k-ant"})
	}()
	go func() {
		defer wg.Done()
		errs <- s1.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "k-open"})
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	list, err := s1.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, ProviderAnthropic, list[0].Provider)
	assert.Equal(t, ProviderOpenAI, list[1].Provider)

	active, err := s2.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderOpenAI, active)
}

func TestStore_RecoverFallbackAfterKeyringRecoveryAndTransientReadError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file fallback is unsupported on Windows")
	}

	kr := NewMemoryKeyring()
	kr.SetGetErr(errors.New("keyring down"))
	kr.SetSetErr(errors.New("keyring down"))
	fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
	var warnBuf bytes.Buffer

	// Store 1 writes to fallback file while keyring is down.
	s1 := NewStore(StoreOptions{
		Keyring:    kr,
		FilePath:   fallbackPath,
		WarnWriter: &warnBuf,
		GOOS:       "linux",
	})
	ctx := t.Context()
	require.NoError(t, s1.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-from-earlier-fallback",
	}))

	// Store 2 sees a recovered healthy keyring (empty), yet recovers the fallback record.
	kr.SetGetErr(nil)
	kr.SetSetErr(nil)
	s2 := NewStore(StoreOptions{
		Keyring:  kr,
		FilePath: fallbackPath,
		GOOS:     "linux",
	})
	assert.Equal(t, BackendKeyring, s2.Info(ctx).Backend)

	got, err := s2.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-from-earlier-fallback", got.APIKey)

	list, err := s2.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, ProviderOpenAI, list[0].Provider)

	active, err := s2.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderOpenAI, active)

	// Deleting via recovered Store 2 removes from file store too.
	require.NoError(t, s2.Delete(ctx, ProviderOpenAI))
	_, err = s2.Get(ctx, ProviderOpenAI)
	assert.ErrorIs(t, err, ErrNotFound)

	// Transient keyring read error + ErrNotFound in file must NOT permanently switch Store away from keyring.
	kr3 := NewMemoryKeyring()
	require.NoError(t, kr3.Set(ServiceName, providerKeyringUser(ProviderAnthropic), `{"provider":"anthropic","kind":"api_key","api_key":"sk-ant-ok"}`))
	require.NoError(t, kr3.Set(ServiceName, keyringIndexUser, `{"providers":["anthropic"]}`))

	kr3.SetGetErr(errors.New("transient read failure"))
	s3 := NewStore(StoreOptions{
		Keyring:  kr3,
		FilePath: filepath.Join(t.TempDir(), "nonexistent.json"),
		GOOS:     "linux",
	})
	_, err = s3.Get(ctx, ProviderOpenAI)
	assert.ErrorIs(t, err, ErrNotFound)

	// Keyring recovers; Store 3 still reads from keyring!
	kr3.SetGetErr(nil)
	assert.Equal(t, BackendKeyring, s3.Info(ctx).Backend)
	ant, err := s3.Get(ctx, ProviderAnthropic)
	require.NoError(t, err)
	assert.Equal(t, "sk-ant-ok", ant.APIKey)
}

func TestStore_PerProviderFallbackNewerFileWinsAndDeletePreservesKeyringError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file fallback is unsupported on Windows")
	}

	kr := NewMemoryKeyring()
	fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
	var warnBuf bytes.Buffer
	s := NewStore(StoreOptions{
		Keyring:    kr,
		FilePath:   fallbackPath,
		WarnWriter: &warnBuf,
		GOOS:       "linux",
	})
	ctx := t.Context()

	tOld := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	tNew := tOld.Add(time.Minute)

	// Store both OpenAI (old) and Anthropic in healthy keyring.
	require.NoError(t, s.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-old", UpdatedAt: tOld}))
	require.NoError(t, s.Set(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant", UpdatedAt: tOld}))

	// Keyring fails for OpenAI update; OpenAI newer record goes to fallback file.
	kr.SetSetErr(errors.New("keyring write refused"))
	require.NoError(t, s.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-new-file", UpdatedAt: tNew}))

	// Even on same store instance after fallback write, Anthropic in keyring must remain visible!
	kr.SetSetErr(nil)
	ant, err := s.Get(ctx, ProviderAnthropic)
	require.NoError(t, err)
	assert.Equal(t, "sk-ant", ant.APIKey)

	// Reconstructed store sees newer fallback OpenAI record over stale keyring record in Get & List.
	s2 := NewStore(StoreOptions{Keyring: kr, FilePath: fallbackPath, GOOS: "linux"})
	gotOpen, err := s2.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-new-file", gotOpen.APIKey)

	list, err := s2.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, ProviderAnthropic, list[0].Provider)
	assert.Equal(t, ProviderOpenAI, list[1].Provider)
	assert.True(t, list[1].UpdatedAt.Equal(tNew), "List merge must reflect newer fallback UpdatedAt")

	// Deleting the active provider clears active selection.
	// Use Gemini so OpenAI remains present in keyring for the delete-error check below.
	require.NoError(t, s2.SetActiveRecord(ctx, Record{Provider: ProviderGemini, Kind: KindAPIKey, APIKey: "sk-clear-me"}))
	require.NoError(t, s2.Delete(ctx, ProviderGemini))
	active, err := s2.GetActive(ctx)
	require.NoError(t, err)
	assert.Empty(t, active)

	// Delete must return keyring deletion error instead of masking it with file cleanup success.
	kr.SetDeleteErr(errors.New("keyring delete denied"))
	delErr := s2.Delete(ctx, ProviderOpenAI)
	require.Error(t, delErr)
	assert.Contains(t, delErr.Error(), "keyring delete denied")
}

func TestStore_FallbackSetActiveBeatsOlderKeyringAndRecordRedactsLogs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file fallback is unsupported on Windows")
	}

	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	kr := NewMemoryKeyring()
	fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
	s := NewStore(StoreOptions{
		Keyring:  kr,
		FilePath: fallbackPath,
		GOOS:     "linux",
		Now:      func() time.Time { return now },
	})
	ctx := t.Context()

	require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-open"}))
	now = now.Add(time.Minute)
	kr.SetSetErr(errors.New("keyring write refused"))
	require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant"}))

	kr.SetSetErr(nil)
	s2 := NewStore(StoreOptions{Keyring: kr, FilePath: fallbackPath, GOOS: "linux"})
	active, err := s2.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderAnthropic, active)

	// Record LogValue / String / Redacted must strip secrets, BaseURL tokens, and URL paths.
	rec := Record{
		Provider:     ProviderOpenAI,
		Kind:         KindAPIKey,
		APIKey:       "sk-secret-raw",
		AccessToken:  "acc-raw",
		RefreshToken: "ref-raw",
		BaseURL:      "https://user:pass@proxy.example:8443/v1/secret-path-token?api_key=leak#frag",
	}
	assert.NotContains(t, rec.String(), "sk-secret-raw")
	assert.NotContains(t, rec.String(), "secret-path-token")
	var logBuf bytes.Buffer
	slog.New(slog.NewTextHandler(&logBuf, nil)).Info("inspect", "rec", rec)
	assert.NotContains(t, logBuf.String(), "sk-secret-raw")
	assert.NotContains(t, logBuf.String(), "acc-raw")
	assert.NotContains(t, logBuf.String(), "pass")
	assert.NotContains(t, logBuf.String(), "leak")
	assert.NotContains(t, logBuf.String(), "secret-path-token")
	assert.Equal(t, "https://proxy.example:8443", rec.Redacted(now).BaseURL)

	// SetActiveRecord atomically updates record + active provider.
	require.NoError(t, s.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-atomic",
	}))
	activeAtomic, err := s.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderOpenAI, activeAtomic)

	// Windows Info() with DisableKeychain returns "unsupported".
	winStore := NewStore(StoreOptions{
		Keyring:         NewMemoryKeyring(),
		DisableKeychain: true,
		GOOS:            "windows",
	})
	assert.Equal(t, "unsupported", winStore.Info(ctx).Backend)
}

func TestStore_SetActiveRecordRollbackOnActivationFailure(t *testing.T) {
	kr := NewMemoryKeyring()
	fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
	s := NewStore(StoreOptions{
		Keyring:  kr,
		FilePath: fallbackPath,
		GOOS:     "windows", // Disable file fallback so activation failure triggers rollback cleanly.
	})
	ctx := t.Context()

	require.NoError(t, s.Set(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-original",
	}))
	require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant"}))

	fb := s.(*fallbackStore)
	// Make only the active-provider keyring write fail while record write succeeds.
	hookKr := &failUserSetKeyring{
		Keyring:  kr,
		failUser: keyringActiveUser,
		failErr:  errors.New("active write denied"),
	}
	fb.keyring = hookKr

	err := fb.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-overwritten",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "active write denied")

	fb.keyring = kr
	got, err := fb.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-original", got.APIKey, "existing record must be restored when activation fails")
	active, err := fb.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderAnthropic, active)

	// Brand new provider rolled back via Delete when activation fails.
	fb.keyring = hookKr
	err = fb.SetActiveRecord(ctx, Record{
		Provider: "custom-provider",
		Kind:     KindAPIKey,
		APIKey:   "sk-brand-new",
	})
	require.Error(t, err)
	fb.keyring = kr
	_, err = fb.Get(ctx, "custom-provider")
	assert.ErrorIs(t, err, ErrNotFound, "new record must be deleted when activation fails")

	// Transient rollback-read error aborts SetActiveRecord cleanly without mutating the record.
	kr.SetGetErr(errors.New("transient snapshot read failure"))
	err = fb.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-should-not-write",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "transient snapshot read failure")
	kr.SetGetErr(nil)
	gotAfterTransient, err := fb.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-original", gotAfterTransient.APIKey)

	// DisableKeychain + ForceFile exercises file-direct Get/List/GetActive/SetActiveRecord.
	if runtime.GOOS != "windows" {
		directStore := NewStore(StoreOptions{
			FilePath:        filepath.Join(t.TempDir(), "direct.json"),
			DisableKeychain: true,
			WarnWriter:      io.Discard,
			GOOS:            "linux",
		}).(*fallbackStore)
		require.NoError(t, directStore.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-direct",
		}))
		directGot, err := directStore.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-direct", directGot.APIKey)
		directList, err := directStore.List(ctx)
		require.NoError(t, err)
		assert.Len(t, directList, 1)
		directActive, err := directStore.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, directActive)
	}

	// Set index-update failure restores previous keyring state on rollback.
	hookIdxKr := &failUserSetKeyring{
		Keyring:  kr,
		failUser: keyringIndexUser,
		failErr:  errors.New("index write failed"),
	}
	fb.keyring = hookIdxKr
	err = fb.Set(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-index-fail",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "index write failed")
	fb.keyring = kr
	afterIdxFail, err := fb.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-original", afterIdxFail.APIKey)

	// When both activation and rollback fail, return an explicit partial-update error wrapping both causes.
	rbFailErr := errors.New("restore denied")
	actFailErr := errors.New("activate denied")
	fb.keyring = &failActivationAndRestoreKeyring{
		Keyring: kr,
		actErr:  actFailErr,
		rbErr:   rbFailErr,
		target:  providerKeyringUser(ProviderOpenAI),
	}
	err = fb.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-partial",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, actFailErr)
	assert.ErrorIs(t, err, rbFailErr)
	assert.Contains(t, err.Error(), "partially updated")
	fb.keyring = kr

	// First-time SetActiveRecord on Linux falls back cleanly when keyring is unavailable and file does not yet exist.
	if runtime.GOOS != "windows" {
		headlessKr := NewMemoryKeyring()
		headlessKr.SetGetErr(errors.New("no dbus secret service"))
		headlessKr.SetSetErr(errors.New("no dbus secret service"))
		headlessPath := filepath.Join(t.TempDir(), ".itemize", "credentials.json")
		var warnBuf bytes.Buffer
		headlessStore := NewStore(StoreOptions{
			Keyring:    headlessKr,
			FilePath:   headlessPath,
			WarnWriter: &warnBuf,
			GOOS:       "linux",
		}).(*fallbackStore)
		require.NoError(t, headlessStore.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-headless-first",
		}))
		st, statErr := os.Stat(headlessPath)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
		assert.Contains(t, warnBuf.String(), headlessPath)
		activeHeadless, err := headlessStore.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, activeHeadless)
	}
}

func TestStore_DeleteProbeConfirmedAbsenceClearsActiveMetadata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file fallback is unsupported on Windows")
	}
	kr := NewMemoryKeyring()
	fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
	s := NewStore(StoreOptions{
		Keyring:  kr,
		FilePath: fallbackPath,
		GOOS:     "linux",
	})
	ctx := t.Context()

	require.NoError(t, s.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-1",
	}))

	// Simulate an orphaned active pointer where the provider key is already missing from keyring,
	// and keyring.Delete returns a non-NotFound backend error before the Get probe confirms absence.
	require.NoError(t, kr.Delete(ServiceName, providerKeyringUser(ProviderOpenAI)))
	kr.SetDeleteErr(errors.New("delete temporarily unsupported"))
	require.NoError(t, s.Delete(ctx, ProviderOpenAI))

	active, err := s.GetActive(ctx)
	require.NoError(t, err)
	assert.Empty(t, active, "probe-confirmed absence must clear active selection")

	// When keyring is healthy and Delete removes the last fallback file entry, Info reflects BackendKeyring again.
	krInfo := NewMemoryKeyring()
	krInfo.SetSetErr(errors.New("temporary keyring write outage"))
	pathInfo := filepath.Join(t.TempDir(), "creds.json")
	sInfo := NewStore(StoreOptions{
		Keyring:    krInfo,
		FilePath:   pathInfo,
		WarnWriter: io.Discard,
		GOOS:       "linux",
	})
	require.NoError(t, sInfo.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-fallback-tmp"}))
	assert.Equal(t, BackendFile, sInfo.Info(ctx).Backend)

	krInfo.SetSetErr(nil)
	require.NoError(t, sInfo.Delete(ctx, ProviderOpenAI))
	assert.Equal(t, BackendKeyring, sInfo.Info(ctx).Backend)

	// SetActiveRecord on Linux falls back to file cleanly when keyring activation fails and rollback succeeds.
	krActFB := NewMemoryKeyring()
	require.NoError(t, krActFB.Set(ServiceName, providerKeyringUser(ProviderOpenAI), `{"provider":"openai","kind":"api_key","api_key":"sk-keep-kr"}`))
	pathActFB := filepath.Join(t.TempDir(), "act-fb.json")
	var actWarn bytes.Buffer
	sActFB := NewStore(StoreOptions{
		Keyring:    krActFB,
		FilePath:   pathActFB,
		WarnWriter: &actWarn,
		GOOS:       "linux",
	}).(*fallbackStore)
	sActFB.keyring = &failUserSetKeyring{
		Keyring:  krActFB,
		failUser: keyringActiveUser,
		failErr:  errors.New("active write unsupported"),
	}
	require.NoError(t, sActFB.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-from-act-fb",
	}))
	assert.Contains(t, actWarn.String(), pathActFB)
	sActFB.keyring = krActFB
	gotActFB, err := sActFB.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-from-act-fb", gotActFB.APIKey)

	// rollbackKeyringRecordLocked must NOT restore when another writer already deleted the entry.
	krFresh := NewMemoryKeyring()
	fbFresh := NewStore(StoreOptions{Keyring: krFresh, FilePath: filepath.Join(t.TempDir(), "r.json"), WarnWriter: io.Discard, GOOS: "linux"}).(*fallbackStore)
	require.NoError(t, fbFresh.rollbackKeyringRecordLocked(ProviderOpenAI, `{"provider":"openai"}`, `{"provider":"openai","kind":"api_key","api_key":"sk-old"}`, nil))
	_, err = krFresh.Get(ServiceName, providerKeyringUser(ProviderOpenAI))
	assert.ErrorIs(t, err, ErrKeyringNotFound)

	// Delete returns non-ErrKeyringNotFound active-selection read errors as a partial cleanup failure.
	require.NoError(t, fbFresh.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-del"}))
	sDelErr := NewStore(StoreOptions{Keyring: krFresh, FilePath: filepath.Join(t.TempDir(), "c.json"), WarnWriter: io.Discard, GOOS: "linux"}).(*fallbackStore)
	sDelErr.keyring = &failActiveGetKeyring{Keyring: krFresh, err: errors.New("active read corrupted")}
	delActiveErr := sDelErr.Delete(ctx, ProviderOpenAI)
	require.Error(t, delActiveErr)
	assert.Contains(t, delActiveErr.Error(), "active read corrupted")

	// StatusSnapshot reads Info, List, and Active consistently.
	require.NoError(t, fbFresh.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-snap"}))
	snapInfo, snapList, snapActive, err := fbFresh.StatusSnapshot(ctx)
	require.NoError(t, err)
	assert.Equal(t, BackendKeyring, snapInfo.Backend)
	assert.Len(t, snapList, 1)
	assert.Empty(t, snapActive)

	// setLocked returns an explicit partial-update error if index write fails and rollback fails.
	idxFailErr := errors.New("index save failed")
	rbSetErr := errors.New("rollback save failed")
	fbFresh.keyring = &failIndexAndRestoreKeyring{
		Keyring:    krFresh,
		targetUser: providerKeyringUser(ProviderOpenAI),
		idxErr:     idxFailErr,
		rbErr:      rbSetErr,
	}
	setPartialErr := fbFresh.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-new-idx"})
	require.Error(t, setPartialErr)
	assert.ErrorIs(t, setPartialErr, idxFailErr)
	assert.ErrorIs(t, setPartialErr, rbSetErr)
}

func TestStore_SetActiveRecordTimestampAndDeleteCrossBackendPreservation(t *testing.T) {
	if runtime.GOOS == osWindows {
		t.Skip("POSIX file fallback is unsupported on Windows")
	}
	ctx := t.Context()

	t.Run("SetActiveRecord stamps activation with current time while preserving older Record.UpdatedAt", func(t *testing.T) {
		t1 := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		t3 := t2.Add(time.Minute)
		now := t2

		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "creds.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		}).(*fallbackStore)

		// During a keyring write outage at t2, Anthropic becomes active in fallback file.
		kr.SetSetErr(errors.New("keyring outage"))
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant"}))
		kr.SetSetErr(nil)

		// At t3, reusing an OpenAI record stamped at t1 (< t2) must activate OpenAI without altering UpdatedAt = t1.
		now = t3
		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider:  ProviderOpenAI,
			Kind:      KindAPIKey,
			APIKey:    "sk-reused",
			UpdatedAt: t1,
		}))
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)
		gotOpen, err := s.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.True(t, gotOpen.UpdatedAt.Equal(t1), "Record.UpdatedAt must be preserved")
	})

	t.Run("deleting older keyring active provider preserves newer file active provider", func(t *testing.T) {
		t1 := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		t3 := t2.Add(time.Minute)
		now := t1

		kr := NewMemoryKeyring()
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filepath.Join(t.TempDir(), "creds.json"),
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})

		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-open"}))

		now = t2
		kr.SetSetErr(errors.New("keyring outage"))
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant"}))
		kr.SetSetErr(nil)

		now = t3
		require.NoError(t, s.Delete(ctx, ProviderOpenAI))
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, active)
	})

	t.Run("deleting older file active provider preserves newer keyring active provider", func(t *testing.T) {
		t1 := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		t3 := t2.Add(time.Minute)
		now := t1

		kr := NewMemoryKeyring()
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filepath.Join(t.TempDir(), "creds.json"),
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})

		kr.SetSetErr(errors.New("keyring outage"))
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant"}))
		kr.SetSetErr(nil)

		now = t2
		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-open",
		}))

		// Anthropic must still be recorded in fallback file immediately before Delete(Anthropic).
		fileActiveBefore, fErr := s.(*fallbackStore).file.GetActive(ctx)
		require.NoError(t, fErr)
		assert.Equal(t, ProviderAnthropic, fileActiveBefore)

		now = t3
		require.NoError(t, s.Delete(ctx, ProviderAnthropic))
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)
	})

	t.Run("Windows file-direct Delete rejects before FileStore", func(t *testing.T) {
		winStore := NewStore(StoreOptions{
			FilePath:        filepath.Join(t.TempDir(), "win-creds.json"),
			DisableKeychain: true,
			GOOS:            osWindows,
		})
		err := winStore.Delete(ctx, ProviderOpenAI)
		assert.ErrorIs(t, err, ErrWindowsFileFallbackUnsupported)
	})

	t.Run("StatusSnapshot covers file-direct mode cleanly", func(t *testing.T) {
		directPath := filepath.Join(t.TempDir(), "snap-direct.json")
		direct := NewStore(StoreOptions{
			FilePath:        directPath,
			DisableKeychain: true,
			WarnWriter:      io.Discard,
			GOOS:            "linux",
		}).(*fallbackStore)
		require.NoError(t, direct.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-snap-direct",
		}))
		info, list, active, err := direct.StatusSnapshot(ctx)
		require.NoError(t, err)
		assert.Equal(t, BackendFile, info.Backend)
		assert.Equal(t, directPath, info.Path)
		assert.Len(t, list, 1)
		assert.Equal(t, ProviderOpenAI, active)
	})

	t.Run("fixed clock write sequence lets latest write win across fallback and keyring recovery", func(t *testing.T) {
		fixedNow := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "seq-creds.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return fixedNow },
		})

		// 1) Save key A to keyring at fixed timestamp.
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-key-A",
			Model:    "model-A",
		}))

		// 2) Keyring Set fails -> save key B to fallback file at the exact same timestamp.
		kr.SetSetErr(errors.New("keyring write outage"))
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-key-B",
			Model:    "model-B",
		}))
		kr.SetSetErr(nil)

		gotB, err := s.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-key-B", gotB.APIKey)

		listB, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, listB, 1)
		assert.Equal(t, "model-B", listB[0].Model)

		// 3) Keyring recovers -> save key C at the same timestamp -> C wins over B.
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-key-C",
			Model:    "model-C",
		}))

		gotC, err := s.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-key-C", gotC.APIKey)

		listC, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, listC, 1)
		assert.Equal(t, "model-C", listC[0].Model)
	})

	t.Run("malformed JSON in active selection returns decode error while plain legacy value works", func(t *testing.T) {
		kr := NewMemoryKeyring()
		fb := NewStore(StoreOptions{
			Keyring:  kr,
			FilePath: filepath.Join(t.TempDir(), "active-decode.json"),
			GOOS:     "linux",
		}).(*fallbackStore)

		require.NoError(t, kr.Set(ServiceName, keyringActiveUser, `{"provider":`))
		_, _, _, _, err := fb.loadKeyringActiveLocked()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode keyring active selection")

		require.NoError(t, kr.Set(ServiceName, keyringActiveUser, "OpenAI "))
		active, ts, seq, _, err := fb.loadKeyringActiveLocked()
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)
		assert.True(t, ts.IsZero())
		assert.Zero(t, seq)
	})

	t.Run("failed keyring read during replacement does not let recovered older keyring sequence hide newer file write", func(t *testing.T) {
		t1 := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		now := t1

		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "outage-read.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})

		// Seed OpenAI in keyring with high WriteSeq = 5 at t1.
		require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderOpenAI), `{"provider":"openai","kind":"api_key","api_key":"sk-seq5","model":"m-seq5","updated_at":"2026-12-05T11:00:00Z","written_at":"2026-12-05T11:00:00Z","write_seq":5}`))
		require.NoError(t, kr.Set(ServiceName, keyringIndexUser, `{"providers":["openai"]}`))

		// Keyring read & write fail at t2 -> Set writes replacement to fallback file (WriteSeq=1, WrittenAt=t2).
		now = t2
		kr.SetGetErr(errors.New("keyring read failed"))
		kr.SetSetErr(errors.New("keyring write failed"))
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-new-fallback",
			Model:    "m-new-fallback",
		}))

		// Keyring recovers; Get and List must return the newer replacement instead of stale WriteSeq=5.
		kr.SetGetErr(nil)
		kr.SetSetErr(nil)
		got, err := s.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-new-fallback", got.APIKey)

		list, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, "m-new-fallback", list[0].Model)
	})

	t.Run("frozen clock active sequence breaks ties across fallback and keyring recovery", func(t *testing.T) {
		fixedNow := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "active-seq.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return fixedNow },
		})

		// 1) SetActiveRecord(OpenAI) on keyring at t.
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-open"}))

		// 2) SetActiveRecord(Anthropic) falls back to file at the exact same timestamp -> Anthropic wins.
		kr.SetSetErr(errors.New("keyring active write denied"))
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant"}))
		kr.SetSetErr(nil)
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, active)

		// 3) Delete(Anthropic) clears active at the exact same timestamp -> cleared.
		require.NoError(t, s.Delete(ctx, ProviderAnthropic))
		active, err = s.GetActive(ctx)
		require.NoError(t, err)
		assert.Empty(t, active)

		// 4) Keyring recovers and sets OpenAI at the exact same timestamp -> OpenAI supersedes file.
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-open-2"}))
		active, err = s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)
	})

	t.Run("successful keyring replacement retires stale fallback copy so outage cannot revive revoked key", func(t *testing.T) {
		t1 := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		now := t1

		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "retire-creds.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})

		// Fallback stores revoked/old key B while keyring write fails.
		kr.SetSetErr(errors.New("keyring write outage"))
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-old-revoked",
		}))
		kr.SetSetErr(nil)

		// Keyring recovers and commits replacement key C -> retires stale fallback copy B.
		now = t2
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-current",
		}))

		// Even if keyring reads subsequently fail, Get must NOT resurrect sk-old-revoked.
		kr.SetGetErr(errors.New("keyring read outage"))
		_, err := s.Get(ctx, ProviderOpenAI)
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("backward clock skew still preserves logical replacement and active changes", func(t *testing.T) {
		now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "skew-creds.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})

		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-t100"}))

		// Clock moves backward by 10 minutes before fallback replacement & active change.
		now = now.Add(-10 * time.Minute)
		kr.SetSetErr(errors.New("keyring write outage"))
		require.NoError(t, s.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-t90-newer"}))
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant-t90"}))
		kr.SetSetErr(nil)

		got, err := s.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-t90-newer", got.APIKey)
		list, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, list, 2)
		assert.Equal(t, ProviderAnthropic, list[0].Provider)
		assert.Equal(t, ProviderOpenAI, list[1].Provider)
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, active)

		// Clock moves backward another 10 minutes before deleting active provider to clear selection.
		now = now.Add(-10 * time.Minute)
		require.NoError(t, s.Delete(ctx, ProviderAnthropic))
		active, err = s.GetActive(ctx)
		require.NoError(t, err)
		assert.Empty(t, active)
	})

	t.Run("fixed clock plus keyring read outage still orders fallback writes ahead of stale WriteSeq=5", func(t *testing.T) {
		fixedNow := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "read-outage-seq.json")

		seedBytes, err := json.Marshal(Record{
			Provider:  ProviderOpenAI,
			Kind:      KindAPIKey,
			APIKey:    "sk-seq5-old",
			Model:     "model-seq5",
			UpdatedAt: fixedNow,
			WrittenAt: fixedNow,
			WriteSeq:  5,
		})
		require.NoError(t, err)
		require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderOpenAI), string(seedBytes)))
		require.NoError(t, kr.Set(ServiceName, keyringIndexUser, `{"providers":["openai"]}`))
		activeBytes, err := json.Marshal(keyringActiveRecord{
			Provider:  ProviderOpenAI,
			UpdatedAt: fixedNow,
			ActiveSeq: 5,
		})
		require.NoError(t, err)
		require.NoError(t, kr.Set(ServiceName, keyringActiveUser, string(activeBytes)))

		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return fixedNow },
		})

		// Both keyring Get and Set fail at identical timestamp T.
		kr.SetGetErr(errors.New("keyring read offline"))
		kr.SetSetErr(errors.New("keyring write offline"))
		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-fallback-winner",
			Model:    "model-fallback",
		}))

		// Keyring recovers; Get, List, GetActive, StatusSnapshot must all return newer fallback writes.
		kr.SetGetErr(nil)
		kr.SetSetErr(nil)

		got, err := s.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-fallback-winner", got.APIKey)

		list, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, "model-fallback", list[0].Model)

		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)

		_, snapCreds, snapActive, err := s.StatusSnapshot(ctx)
		require.NoError(t, err)
		require.Len(t, snapCreds, 1)
		assert.Equal(t, "model-fallback", snapCreds[0].Model)
		assert.Equal(t, ProviderOpenAI, snapActive)

		// Next write while keyring is online observes fallback ID and wins over it.
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-recovered-newest",
			Model:    "model-newest",
		}))
		gotNewest, err := s.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-recovered-newest", gotNewest.APIKey)
	})

	t.Run("retirement failure after keyring commit returns error and retry cleans up stale file copy", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0o500 does not restrict root")
		}
		now := time.Date(2026, 12, 5, 11, 30, 0, 0, time.UTC)
		kr := NewMemoryKeyring()
		dir := t.TempDir()
		fallbackPath := filepath.Join(dir, "creds.json")
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		}).(*fallbackStore)

		kr.SetSetErr(errors.New("keyring outage"))
		require.NoError(t, s.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-old-file"}))
		kr.SetSetErr(nil)

		// Make fallback dir read-only so retireRecordIfSuperseded fails after keyring write.
		require.NoError(t, os.Chmod(dir, 0o500))
		now = now.Add(time.Minute)
		err := s.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-kr-partial"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "retire superseded fallback file copy")
		var cleanupErr *FallbackCleanupError
		require.ErrorAs(t, err, &cleanupErr)
		assert.Equal(t, ProviderOpenAI, cleanupErr.Provider)
		require.Error(t, cleanupErr.Unwrap())

		actErr := s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-kr-act-partial"})
		require.Error(t, actErr)
		assert.Contains(t, actErr.Error(), "retire superseded fallback file copy")
		var actCleanupErr *FallbackCleanupError
		require.ErrorAs(t, actErr, &actCleanupErr)
		assert.Equal(t, ProviderOpenAI, actCleanupErr.Provider)

		// Restore permissions and retry: succeeds and retires stale file copy so outage does not resurrect sk-old-file.
		require.NoError(t, os.Chmod(dir, 0o700))
		now = now.Add(time.Minute)
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-kr-final"}))

		kr.SetGetErr(errors.New("keyring outage"))
		_, err = s.Get(ctx, ProviderOpenAI)
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("Delete during full keyring outage deletes fallback copy and masks stale keyring copy on recovery", func(t *testing.T) {
		now := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "tombstone-creds.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		}).(*fallbackStore)

		// Pre-existing older credential & active provider in keyring.
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-stale-kr"}))

		// Keyring enters full outage (Get, Set, Delete all fail).
		now = now.Add(time.Minute)
		kr.SetGetErr(errors.New("keyring offline"))
		kr.SetSetErr(errors.New("keyring offline"))
		kr.SetDeleteErr(errors.New("keyring offline"))

		// User writes fallback credential while offline, then deletes it while offline.
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-offline"}))
		now = now.Add(time.Minute)
		require.NoError(t, s.Delete(ctx, ProviderOpenAI))

		_, err := s.Get(ctx, ProviderOpenAI)
		assert.ErrorIs(t, err, ErrNotFound)
		list, err := s.List(ctx)
		require.NoError(t, err)
		assert.Empty(t, list)
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Empty(t, active)

		// Keyring recovers; tombstone masks stale sk-stale-kr and lazily removes it.
		kr.SetGetErr(nil)
		kr.SetSetErr(nil)
		kr.SetDeleteErr(nil)

		_, err = s.Get(ctx, ProviderOpenAI)
		assert.ErrorIs(t, err, ErrNotFound)
		list, err = s.List(ctx)
		require.NoError(t, err)
		assert.Empty(t, list)
		active, err = s.GetActive(ctx)
		require.NoError(t, err)
		assert.Empty(t, active)

		// Saving a fresh credential afterward works cleanly.
		now = now.Add(time.Minute)
		require.NoError(t, s.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-fresh"}))
		got, err := s.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-fresh", got.APIKey)
	})

	t.Run("StatusSnapshot lazy-cleans tombstone, FileStore.SetActiveRecord clears tombstone, and version helpers cover seq and time fallbacks", func(t *testing.T) {
		nestedDir := filepath.Join(t.TempDir(), "lvl1", "lvl2")
		f := NewFileStore(filepath.Join(nestedDir, "creds.json"))
		require.NoError(t, f.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-direct-act"}))
		active, err := f.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)

		t0 := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
		assert.True(t, tombstoneMasksKeyring(fileTombstone{WriteSeq: 3}, Record{WriteSeq: 2}))
		assert.False(t, tombstoneMasksKeyring(fileTombstone{WriteSeq: 2}, Record{WriteSeq: 3}))
		assert.True(t, tombstoneMasksKeyring(fileTombstone{WriteSeq: 1}, Record{WriteSeq: 0}))
		assert.True(t, tombstoneMasksKeyring(fileTombstone{DeletedAt: t0.Add(time.Second)}, Record{WrittenAt: t0}))
		assert.False(t, tombstoneMasksKeyring(fileTombstone{DeletedAt: t0}, Record{WrittenAt: t0.Add(time.Second)}))

		// StatusSnapshot also masks tombstoned keyring entries on recovery.
		now := t0
		kr := NewMemoryKeyring()
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filepath.Join(t.TempDir(), "snap-tomb.json"),
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		}).(*fallbackStore)
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-kr"}))
		now = now.Add(time.Minute)
		kr.SetGetErr(errors.New("off"))
		kr.SetSetErr(errors.New("off"))
		kr.SetDeleteErr(errors.New("off"))
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-fb"}))
		now = now.Add(time.Minute)
		require.NoError(t, s.Delete(ctx, ProviderOpenAI))

		kr.SetGetErr(nil)
		kr.SetSetErr(nil)
		kr.SetDeleteErr(nil)
		_, snapCreds, snapAct, err := s.StatusSnapshot(ctx)
		require.NoError(t, err)
		assert.Empty(t, snapCreds)
		assert.Empty(t, snapAct)
		// Keyring record should have been lazily deleted too.
		_, krErr := kr.Get(ServiceName, providerKeyringUser(ProviderOpenAI))
		assert.ErrorIs(t, krErr, ErrKeyringNotFound)

		// File-direct Delete during outage + overwriting a tombstone via FileStore.Set cleanly clears the tombstone.
		directPath := filepath.Join(t.TempDir(), "direct-del.json")
		fd := NewFileStore(directPath)
		require.NoError(t, fd.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-fd"}))
		fdHandler := NewStore(StoreOptions{FilePath: directPath, DisableKeychain: true, GOOS: "linux"})
		require.NoError(t, fdHandler.Delete(ctx, ProviderOpenAI))
		_, err = fdHandler.Get(ctx, ProviderOpenAI)
		assert.ErrorIs(t, err, ErrNotFound)

		// No-file fallbackStore paths return clean empty/not-found errors.
		noFile := (&fallbackStore{keyring: NewMemoryKeyring(), goos: "linux", now: time.Now})
		_, _, gErr := noFile.getFromFileWithInfoLocked(ctx, ProviderOpenAI)
		assert.ErrorIs(t, gErr, ErrNotFound)
		lRes, lErr := noFile.listFromFileLocked(ctx)
		assert.NoError(t, lErr)
		assert.Empty(t, lRes)
		aRes, aErr := noFile.getActiveFromFileLocked(ctx)
		assert.NoError(t, aErr)
		assert.Empty(t, aRes)

		// MkdirAllDurable fails cleanly if an ancestor component is a regular file.
		blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(blockingFile, []byte("x"), 0o600))
		require.Error(t, MkdirAllDurable(filepath.Join(blockingFile, "sub"), 0o700))

		// Keyring Set after a prior outage Delete cleanly clears any leftover file tombstone.
		kr2 := NewMemoryKeyring()
		fb2 := NewStore(StoreOptions{
			Keyring:    kr2,
			FilePath:   filepath.Join(t.TempDir(), "retire-tomb.json"),
			WarnWriter: io.Discard,
			GOOS:       "linux",
		}).(*fallbackStore)
		kr2.SetGetErr(errors.New("off"))
		kr2.SetSetErr(errors.New("off"))
		kr2.SetDeleteErr(errors.New("off"))
		require.NoError(t, fb2.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-1"}))
		require.NoError(t, fb2.Delete(ctx, ProviderOpenAI))
		kr2.SetGetErr(nil)
		kr2.SetSetErr(nil)
		kr2.SetDeleteErr(nil)
		require.NoError(t, fb2.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-2"}))
		got2, err := fb2.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-2", got2.APIKey)

		// Also verify FileStore.Set directly clears an existing tombstone.
		fdTomb := NewFileStore(filepath.Join(t.TempDir(), "file-tomb.json"))
		kr2.SetGetErr(errors.New("off"))
		kr2.SetSetErr(errors.New("off"))
		kr2.SetDeleteErr(errors.New("off"))
		fb3 := NewStore(StoreOptions{Keyring: kr2, FilePath: fdTomb.path, WarnWriter: io.Discard, GOOS: "linux"})
		require.NoError(t, fb3.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-fb1"}))
		require.NoError(t, fb3.Delete(ctx, ProviderOpenAI))
		require.NoError(t, fdTomb.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-fb2"}))
		got3, err := fdTomb.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-fb2", got3.APIKey)
	})

	t.Run("partial keyring item error keeps readable entries and errors only when item has no fallback", func(t *testing.T) {
		baseKR := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "partial-item.json")
		seed := NewStore(StoreOptions{Keyring: baseKR, FilePath: fallbackPath, WarnWriter: io.Discard, GOOS: "linux"})
		require.NoError(t, seed.Set(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant-ok"}))
		require.NoError(t, seed.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-open-ok"}))

		hook := &failUserGetKeyring{
			Keyring:  baseKR,
			failUser: providerKeyringUser(ProviderOpenAI),
			failErr:  errors.New("openai item locked"),
		}
		partialStore := NewStore(StoreOptions{Keyring: hook, FilePath: fallbackPath, WarnWriter: io.Discard, GOOS: "linux"}).(*fallbackStore)

		// Without fallback copy for OpenAI: List and StatusSnapshot surface the error rather than dropping OpenAI silently.
		_, err := partialStore.List(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "openai item locked")
		_, _, _, err = partialStore.StatusSnapshot(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "openai item locked")

		// Save fallback copy for OpenAI -> both Anthropic (from keyring) and OpenAI (from file) appear in List & StatusSnapshot.
		baseKR.SetSetErr(errors.New("keyring write offline"))
		require.NoError(t, partialStore.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-open-fallback"}))
		baseKR.SetSetErr(nil)

		list, err := partialStore.List(ctx)
		require.NoError(t, err)
		require.Len(t, list, 2)
		assert.Equal(t, ProviderAnthropic, list[0].Provider)
		assert.Equal(t, ProviderOpenAI, list[1].Provider)

		info, snapList, _, err := partialStore.StatusSnapshot(ctx)
		require.NoError(t, err)
		assert.Equal(t, BackendFile, info.Backend)
		require.Len(t, snapList, 2)
	})

	t.Run("corrupt or unreadable existing fallback file fails Get, List, StatusSnapshot, and GetActive instead of returning unchecked keyring copy", func(t *testing.T) {
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "corrupt-fallback.json")
		s := NewStore(StoreOptions{Keyring: kr, FilePath: fallbackPath, WarnWriter: io.Discard, GOOS: "linux"}).(*fallbackStore)
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-old-kr"}))

		// Corrupt the fallback file so it exists on disk but cannot be parsed.
		require.NoError(t, os.WriteFile(fallbackPath, []byte("{corrupt"), 0o600))

		_, err := s.Get(ctx, ProviderOpenAI)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse credentials file")

		_, err = s.List(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse credentials file")

		_, _, _, err = s.StatusSnapshot(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse credentials file")

		_, err = s.GetActive(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse credentials file")
	})

	t.Run("tombstone reconciliation preserves newer other active", func(t *testing.T) {
		t1 := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)

		// Tombstone reconciliation preserves newer file active selection from another provider.
		now := t1
		kr := NewMemoryKeyring()
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filepath.Join(t.TempDir(), "tomb-active-preserve.json"),
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		}).(*fallbackStore)
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-open-kr"}))

		now = now.Add(time.Minute)
		kr.SetGetErr(errors.New("off"))
		kr.SetSetErr(errors.New("off"))
		kr.SetDeleteErr(errors.New("off"))
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-open-fb"}))
		now = now.Add(time.Minute)
		require.NoError(t, s.Delete(ctx, ProviderOpenAI))
		now = now.Add(time.Minute)
		require.NoError(t, s.SetActiveRecord(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant-fb"}))

		kr.SetGetErr(nil)
		kr.SetSetErr(nil)
		kr.SetDeleteErr(nil)
		_, gErr := s.Get(ctx, ProviderOpenAI)
		assert.ErrorIs(t, gErr, ErrNotFound)

		gotActive, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, gotActive)
	})
}

type failUserGetKeyring struct {
	Keyring
	failUser string
	failErr  error
}

func (f *failUserGetKeyring) Get(service, user string) (string, error) {
	if user == f.failUser {
		return "", f.failErr
	}
	return f.Keyring.Get(service, user)
}

type failIndexAndRestoreKeyring struct {
	Keyring
	targetUser  string
	idxErr      error
	rbErr       error
	wroteTarget bool
}

func (f *failIndexAndRestoreKeyring) Set(service, user, password string) error {
	if user == keyringIndexUser {
		return f.idxErr
	}
	if user == f.targetUser {
		if f.wroteTarget {
			return f.rbErr
		}
		f.wroteTarget = true
	}
	return f.Keyring.Set(service, user, password)
}

type failActiveGetKeyring struct {
	Keyring
	err error
}

func (f *failActiveGetKeyring) Get(service, user string) (string, error) {
	if user == keyringActiveUser {
		return "", f.err
	}
	return f.Keyring.Get(service, user)
}

type failActivationAndRestoreKeyring struct {
	Keyring
	actErr  error
	rbErr   error
	target  string
	sawSave bool
}

func (f *failActivationAndRestoreKeyring) Set(service, user, password string) error {
	if user == keyringActiveUser {
		return f.actErr
	}
	if user == f.target {
		if f.sawSave {
			return f.rbErr
		}
		f.sawSave = true
	}
	return f.Keyring.Set(service, user, password)
}

type failUserSetKeyring struct {
	Keyring
	failUser string
	failErr  error
}

func (f *failUserSetKeyring) Set(service, user, password string) error {
	if user == f.failUser {
		return f.failErr
	}
	return f.Keyring.Set(service, user, password)
}

func TestStore_LockWaitCancellation(t *testing.T) {
	t.Run("FileStore Set and SetActiveRecord cancel after flock acquisition without overwriting state", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file fallback is unsupported on Windows")
		}
		for _, tc := range []struct {
			name string
			op   func(context.Context, *FileStore) error
		}{
			{
				name: "Set",
				op: func(ctx context.Context, fs *FileStore) error {
					return fs.Set(ctx, Record{
						Provider: ProviderAnthropic,
						Kind:     KindAPIKey,
						APIKey:   "sk-canceled",
					})
				},
			},
			{
				name: "SetActiveRecord",
				op: func(ctx context.Context, fs *FileStore) error {
					return fs.SetActiveRecord(ctx, Record{
						Provider: ProviderAnthropic,
						Kind:     KindAPIKey,
						APIKey:   "sk-canceled",
					})
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				filePath := filepath.Join(t.TempDir(), "creds.json")
				fs := NewFileStore(filePath)
				require.NoError(t, fs.SetActiveRecord(t.Context(), Record{
					Provider: ProviderOpenAI,
					Kind:     KindAPIKey,
					APIKey:   "sk-keep",
				}))

				unlockProc, err := procguard.LockSidecar(filePath, ensureCredsDir)
				require.NoError(t, err)
				lockReleased := false
				defer func() {
					if !lockReleased {
						unlockProc()
					}
				}()

				entered := make(chan struct{})
				var once sync.Once
				origHook := beforeFileCrossProcessLock
				beforeFileCrossProcessLock = func() {
					once.Do(func() { close(entered) })
				}
				t.Cleanup(func() { beforeFileCrossProcessLock = origHook })

				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() {
					done <- tc.op(ctx, fs)
				}()

				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("worker did not reach lockFileCrossProcess")
				}
				cancel()
				unlockProc()
				lockReleased = true

				gotErr := <-done
				require.ErrorIs(t, gotErr, context.Canceled)

				active, err := fs.GetActive(t.Context())
				require.NoError(t, err)
				assert.Equal(t, ProviderOpenAI, active)
				_, gErr := fs.Get(t.Context(), ProviderAnthropic)
				assert.ErrorIs(t, gErr, ErrNotFound)
			})
		}
	})

	t.Run("FileStore Set and SetActiveRecord reject pre-canceled context before mutating", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file fallback is unsupported on Windows")
		}
		filePath := filepath.Join(t.TempDir(), "creds.json")
		fs := NewFileStore(filePath)
		require.NoError(t, fs.SetActiveRecord(t.Context(), Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-keep",
		}))

		cctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.ErrorIs(t, fs.Set(cctx, Record{Provider: ProviderGemini, Kind: KindAPIKey, APIKey: "AIza-no"}), context.Canceled)
		require.ErrorIs(t, fs.SetActiveRecord(cctx, Record{Provider: ProviderGemini, Kind: KindAPIKey, APIKey: "AIza-no"}), context.Canceled)

		active, err := fs.GetActive(t.Context())
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)
		_, gErr := fs.Get(t.Context(), ProviderGemini)
		assert.ErrorIs(t, gErr, ErrNotFound)
	})

	t.Run("fallbackStore SetActiveRecord cancels after keyring lock without mutating keyring", func(t *testing.T) {
		dir := t.TempDir()
		s := NewStore(StoreOptions{
			Keyring:         NewMemoryKeyring(),
			FilePath:        filepath.Join(dir, "creds.json"),
			KeyringLockPath: filepath.Join(dir, "keyring"),
			WarnWriter:      io.Discard,
			GOOS:            "darwin",
		}).(*fallbackStore)

		require.NoError(t, s.SetActiveRecord(t.Context(), Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-kr-keep",
		}))

		unlockShared, err := s.lockKeyringShared()
		require.NoError(t, err)
		unlocked := false
		defer func() {
			if !unlocked {
				unlockShared()
			}
		}()

		entered := make(chan struct{})
		var once sync.Once
		origHook := beforeKeyringSharedLock
		beforeKeyringSharedLock = func() {
			once.Do(func() { close(entered) })
		}
		t.Cleanup(func() { beforeKeyringSharedLock = origHook })

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- s.SetActiveRecord(ctx, Record{
				Provider: ProviderGemini,
				Kind:     KindAPIKey,
				APIKey:   "AIza-canceled",
			})
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not reach lockKeyringShared")
		}
		cancel()
		unlockShared()
		unlocked = true

		gotErr := <-done
		require.ErrorIs(t, gotErr, context.Canceled)

		active, err := s.GetActive(t.Context())
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)
		_, gErr := s.Get(t.Context(), ProviderGemini)
		assert.ErrorIs(t, gErr, ErrNotFound)
	})
}

func TestMonarchSessionCookie_StorageIsolationRedactionAndGetWithInfo(t *testing.T) {
	ctx := t.Context()
	const rawCookie = "session_id=secret-monarch-session-xyz; csrftoken=csrf-secret-123"
	exp := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)

	t.Run("redaction and HasSecret for SessionCookie", func(t *testing.T) {
		rec := Record{
			Provider:      ProviderMonarch,
			Kind:          KindSessionCookie,
			SessionCookie: rawCookie,
			ExpiresAt:     exp,
		}
		assert.True(t, rec.HasSecret())
		assert.True(t, IsNonAIProvider(ProviderMonarch))
		assert.True(t, IsNonAIProvider("  MONARCH "))
		assert.False(t, IsNonAIProvider("fakeoauth"))
		assert.False(t, IsNonAIProvider(ProviderOpenAI))

		assert.NotContains(t, rec.String(), rawCookie)
		assert.NotContains(t, rec.String(), "secret-monarch-session-xyz")

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		logger.Info("inspect record", "record", rec)
		assert.NotContains(t, logBuf.String(), rawCookie)
		assert.NotContains(t, logBuf.String(), "secret-monarch-session-xyz")
		assert.Contains(t, logBuf.String(), "has_secret=true")

		redacted := rec.Redacted(exp.Add(-time.Hour))
		assert.Equal(t, ProviderMonarch, redacted.Provider)
		assert.Equal(t, KindSessionCookie, redacted.Kind)
		assert.True(t, redacted.HasSecret)
		assert.False(t, redacted.Expired)
	})

	t.Run("Set/GetWithInfo/Delete never mutate ActiveProvider and SetActiveRecord rejects non-AI", func(t *testing.T) {
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "credentials.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filePath,
			GOOS:       "darwin",
			WarnWriter: io.Discard,
		})

		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-ai-key",
		}))

		monarchRec := Record{
			Provider:      ProviderMonarch,
			Kind:          KindSessionCookie,
			SessionCookie: rawCookie,
			ExpiresAt:     exp,
		}
		require.NoError(t, s.Set(ctx, monarchRec))

		// Active AI provider must remain unchanged.
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)

		got, info, err := s.GetWithInfo(ctx, ProviderMonarch)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, rawCookie, got.SessionCookie)
		assert.Equal(t, KindSessionCookie, got.Kind)
		assert.Equal(t, BackendKeyring, info.Backend)
		assert.Empty(t, info.Path)

		// SetActiveRecord must reject Monarch and KindSessionCookie.
		assert.ErrorIs(t, s.SetActiveRecord(ctx, monarchRec), ErrNonAIProvider)
		assert.ErrorIs(t, s.SetActiveRecord(ctx, Record{
			Provider: "MONARCH",
			Kind:     KindAPIKey,
			APIKey:   "sk-not-ai",
		}), ErrNonAIProvider)
		assert.ErrorIs(t, s.SetActiveRecord(ctx, Record{
			Provider:      "custom-cookie",
			Kind:          KindSessionCookie,
			SessionCookie: rawCookie,
		}), ErrNonAIProvider)

		// FileStore direct guards must also reject Monarch / KindSessionCookie.
		fs := newFileStoreWithOS(filepath.Join(t.TempDir(), "direct.json"), "darwin")
		assert.ErrorIs(t, fs.SetActiveRecord(ctx, monarchRec), ErrNonAIProvider)
		assert.ErrorIs(t, fs.SetActiveRecord(ctx, Record{
			Provider:      "custom-cookie",
			Kind:          KindSessionCookie,
			SessionCookie: rawCookie,
		}), ErrNonAIProvider)
		require.NoError(t, fs.Set(ctx, monarchRec))
		fGot, fInfo, err := fs.GetWithInfo(ctx, ProviderMonarch)
		require.NoError(t, err)
		assert.Equal(t, rawCookie, fGot.SessionCookie)
		assert.Equal(t, BackendFile, fInfo.Backend)
		assert.Equal(t, fs.path, fInfo.Path)

		// Deleting Monarch leaves AI active provider untouched.
		require.NoError(t, s.Delete(ctx, ProviderMonarch))
		_, _, err = s.GetWithInfo(ctx, ProviderMonarch)
		assert.ErrorIs(t, err, ErrNotFound)
		activeAfter, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, activeAfter)
	})

	t.Run("Monarch record in fallback file reports BackendFile via GetWithInfo without flipping healthy AI store Info to file", func(t *testing.T) {
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "credentials.json")
		fs := newFileStoreWithOS(filePath, "darwin")
		require.NoError(t, fs.Set(ctx, Record{
			Provider:      ProviderMonarch,
			Kind:          KindSessionCookie,
			SessionCookie: rawCookie,
			ExpiresAt:     exp,
		}))

		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filePath,
			GOOS:       "darwin",
			WarnWriter: io.Discard,
		})
		// Simulate prior usedFile flag while only Monarch exists in fallback file and keyring is healthy.
		fb := s.(*fallbackStore)
		fb.usedFile = true

		// AI store Info / StatusSnapshot must stay BackendKeyring.
		assert.Equal(t, BackendKeyring, s.Info(ctx).Backend)
		snapInfo, _, _, err := s.StatusSnapshot(ctx)
		require.NoError(t, err)
		assert.Equal(t, BackendKeyring, snapInfo.Backend)

		// Monarch GetWithInfo accurately reports the fallback file backend and path.
		got, gotInfo, err := s.GetWithInfo(ctx, ProviderMonarch)
		require.NoError(t, err)
		assert.Equal(t, rawCookie, got.SessionCookie)
		assert.Equal(t, BackendFile, gotInfo.Backend)
		assert.Equal(t, filePath, gotInfo.Path)
	})
}

func TestStore_DeletePreservesLegacyKeyringActivePointer(t *testing.T) {
	if runtime.GOOS == osWindows {
		t.Skip("POSIX file fallback is unsupported on Windows")
	}
	ctx := t.Context()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("zero-timestamp fallback active pointer does not stamp clear masking legacy keyring index active", func(t *testing.T) {
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "creds.json")
		require.NoError(t, kr.Set(ServiceName, keyringIndexUser, `{"providers":["anthropic"],"active_provider":"anthropic"}`))
		require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderAnthropic), `{"provider":"anthropic","kind":"api_key","api_key":"sk-ant"}`))
		// No keyringActiveUser entry: loadKeyringActiveLocked returns ErrKeyringNotFound.
		require.NoError(t, os.WriteFile(fallbackPath, []byte(`{"active_provider":"openai","records":{"openai":{"provider":"openai","kind":"api_key","api_key":"sk-old"}}}`), 0o600))

		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})

		beforeActive, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, beforeActive)

		require.NoError(t, s.Delete(ctx, ProviderOpenAI))

		afterActive, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, afterActive, "deleting zero-timestamp fallback entry must not mask legacy keyring active provider")
	})

	t.Run("timestamped fallback active pointer that beat legacy keyring still stamps clear on delete", func(t *testing.T) {
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "creds.json")
		require.NoError(t, kr.Set(ServiceName, keyringIndexUser, `{"providers":["anthropic"],"active_provider":"anthropic"}`))
		require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderAnthropic), `{"provider":"anthropic","kind":"api_key","api_key":"sk-ant"}`))
		require.NoError(t, os.WriteFile(fallbackPath, []byte(`{"active_provider":"openai","active_updated_at":"2026-12-26T11:00:00Z","active_seq":1,"records":{"openai":{"provider":"openai","kind":"api_key","api_key":"sk-new"}}}`), 0o600))

		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})

		beforeActive, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, beforeActive)

		require.NoError(t, s.Delete(ctx, ProviderOpenAI))

		afterActive, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Empty(t, afterActive, "deleting the newer timestamped fallback active provider should clear active selection")
	})

	t.Run("zero-timestamp fallback active pointer does not stamp clear masking legacy keyring index active with empty keyringActiveUser", func(t *testing.T) {
		for name, rawActive := range map[string]string{
			"empty string":          "",
			"empty provider object": `{"provider":""}`,
		} {
			t.Run(name, func(t *testing.T) {
				kr := NewMemoryKeyring()
				fallbackPath := filepath.Join(t.TempDir(), "creds.json")
				require.NoError(t, kr.Set(ServiceName, keyringIndexUser, `{"providers":["anthropic"],"active_provider":"anthropic"}`))
				require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderAnthropic), `{"provider":"anthropic","kind":"api_key","api_key":"sk-ant"}`))
				require.NoError(t, kr.Set(ServiceName, keyringActiveUser, rawActive))
				require.NoError(t, os.WriteFile(fallbackPath, []byte(`{"active_provider":"openai","records":{"openai":{"provider":"openai","kind":"api_key","api_key":"sk-old"}}}`), 0o600))

				s := NewStore(StoreOptions{
					Keyring:    kr,
					FilePath:   fallbackPath,
					WarnWriter: io.Discard,
					GOOS:       "linux",
					Now:        func() time.Time { return now },
				})

				beforeActive, err := s.GetActive(ctx)
				require.NoError(t, err)
				assert.Equal(t, ProviderAnthropic, beforeActive)

				require.NoError(t, s.Delete(ctx, ProviderOpenAI))

				afterActive, err := s.GetActive(ctx)
				require.NoError(t, err)
				assert.Equal(t, ProviderAnthropic, afterActive, "deleting zero-timestamp fallback entry must not mask legacy keyring active provider")
			})
		}
	})

	t.Run("saveKeyringIndexLocked failure still avoids stamping clear over legacy keyring index active", func(t *testing.T) {
		kr := NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "creds.json")
		require.NoError(t, kr.Set(ServiceName, keyringIndexUser, `{"providers":["anthropic","openai"],"active_provider":"anthropic"}`))
		require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderAnthropic), `{"provider":"anthropic","kind":"api_key","api_key":"sk-ant"}`))
		require.NoError(t, os.WriteFile(fallbackPath, []byte(`{"active_provider":"openai","records":{"openai":{"provider":"openai","kind":"api_key","api_key":"sk-old"}}}`), 0o600))

		idxSaveErr := errors.New("index save failed")
		s := NewStore(StoreOptions{
			Keyring:    &failIndexAndRestoreKeyring{Keyring: kr, idxErr: idxSaveErr},
			FilePath:   fallbackPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})

		err := s.Delete(ctx, ProviderOpenAI)
		require.ErrorIs(t, err, idxSaveErr)

		afterActive, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, afterActive, "failed index save during delete must not stamp a clear masking legacy keyring active provider")
	})

	t.Run("loadKeyringIndexLocked and loadKeyringActiveLocked read failures avoid stamping clear over legacy keyring index active", func(t *testing.T) {
		readErr := errors.New("transient keyring read failure")
		for name, tc := range map[string]struct {
			failUser  string
			rawActive string
			setActive bool
		}{
			"index read failure with missing keyringActiveUser": {
				failUser: keyringIndexUser,
			},
			"index read failure with empty keyringActiveUser": {
				failUser:  keyringIndexUser,
				rawActive: "",
				setActive: true,
			},
			"active read failure": {
				failUser: keyringActiveUser,
			},
		} {
			t.Run(name, func(t *testing.T) {
				kr := NewMemoryKeyring()
				fallbackPath := filepath.Join(t.TempDir(), "creds.json")
				require.NoError(t, kr.Set(ServiceName, keyringIndexUser, `{"providers":["anthropic"],"active_provider":"anthropic"}`))
				require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderAnthropic), `{"provider":"anthropic","kind":"api_key","api_key":"sk-ant"}`))
				if tc.setActive {
					require.NoError(t, kr.Set(ServiceName, keyringActiveUser, tc.rawActive))
				}
				require.NoError(t, os.WriteFile(fallbackPath, []byte(`{"active_provider":"openai","records":{"openai":{"provider":"openai","kind":"api_key","api_key":"sk-old"}}}`), 0o600))

				failing := NewStore(StoreOptions{
					Keyring:    &failUserGetKeyring{Keyring: kr, failUser: tc.failUser, failErr: readErr},
					FilePath:   fallbackPath,
					WarnWriter: io.Discard,
					GOOS:       "linux",
					Now:        func() time.Time { return now },
				})

				err := failing.Delete(ctx, ProviderOpenAI)
				require.ErrorIs(t, err, readErr)

				recovered := NewStore(StoreOptions{
					Keyring:    kr,
					FilePath:   fallbackPath,
					WarnWriter: io.Discard,
					GOOS:       "linux",
					Now:        func() time.Time { return now },
				})
				afterActive, err := recovered.GetActive(ctx)
				require.NoError(t, err)
				assert.Equal(t, ProviderAnthropic, afterActive, "keyring read failure during delete must not stamp a clear masking legacy keyring active provider")
			})
		}
	})
}

func TestStore_ActivateExisting(t *testing.T) {
	testenv.Isolate(t)
	ctx := t.Context()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	strPtr := func(s string) *string { return &s }

	t.Run("keyring mode preserves, updates, and resets model and enforces validation guards", func(t *testing.T) {
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "credentials.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filePath,
			WarnWriter: io.Discard,
			GOOS:       "darwin",
			Now:        func() time.Time { return now },
		})

		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-openai-1",
			Model:    "gpt-4o-mini",
		}))
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderAnthropic,
			Kind:     KindAPIKey,
			APIKey:   "sk-ant-1",
			Model:    "claude-sonnet-4-5",
		}))
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOllama,
			Kind:     KindLocal,
			BaseURL:  "http://127.0.0.1:11434/v1",
			Model:    "llama3.2",
		}))
		require.NoError(t, s.Set(ctx, Record{
			Provider:    ProviderChatGPT,
			Kind:        KindOAuthPKCE,
			AccessToken: "tok-expired",
			ExpiresAt:   now.Add(-time.Minute),
		}))
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderGemini,
			Kind:     KindAPIKey,
		}))
		require.NoError(t, s.Set(ctx, Record{
			Provider:      ProviderMonarch,
			Kind:          KindSessionCookie,
			SessionCookie: "session_id=abc",
		}))

		// Switch to anthropic with nil model -> preserves stored model.
		rec, err := s.ActivateExisting(ctx, ProviderAnthropic, nil)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, rec.Provider)
		assert.Equal(t, "sk-ant-1", rec.APIKey)
		assert.Equal(t, "claude-sonnet-4-5", rec.Model)
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, active)

		// Update anthropic model.
		rec, err = s.ActivateExisting(ctx, ProviderAnthropic, strPtr("  claude-opus-4-1  "))
		require.NoError(t, err)
		assert.Equal(t, "claude-opus-4-1", rec.Model)
		stored, err := s.Get(ctx, ProviderAnthropic)
		require.NoError(t, err)
		assert.Equal(t, "claude-opus-4-1", stored.Model)
		assert.Equal(t, "sk-ant-1", stored.APIKey)

		// Reset non-local model to empty (provider default).
		rec, err = s.ActivateExisting(ctx, ProviderAnthropic, strPtr("   "))
		require.NoError(t, err)
		assert.Empty(t, rec.Model)
		stored, err = s.Get(ctx, ProviderAnthropic)
		require.NoError(t, err)
		assert.Empty(t, stored.Model)

		// Local provider rejects clearing model, allows updating model.
		_, err = s.ActivateExisting(ctx, ProviderOllama, strPtr(""))
		require.ErrorIs(t, err, ErrLocalModelRequired)
		active, err = s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, active, "failed local clear must not switch active provider")

		rec, err = s.ActivateExisting(ctx, ProviderOllama, strPtr("qwen2.5:7b"))
		require.NoError(t, err)
		assert.Equal(t, ProviderOllama, rec.Provider)
		assert.Equal(t, "qwen2.5:7b", rec.Model)
		assert.Equal(t, "http://127.0.0.1:11434/v1", rec.BaseURL)
		active, err = s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOllama, active)

		// Guard checks: empty, non-AI, missing, expired, missing secret must fail without mutating active.
		_, err = s.ActivateExisting(ctx, "  ", nil)
		require.Error(t, err)
		_, err = s.ActivateExisting(ctx, ProviderMonarch, nil)
		require.ErrorIs(t, err, ErrNonAIProvider)
		_, err = s.ActivateExisting(ctx, ProviderOpenRouter, nil)
		require.ErrorIs(t, err, ErrNotFound)
		_, err = s.ActivateExisting(ctx, ProviderChatGPT, nil)
		require.ErrorIs(t, err, ErrCredentialExpired)
		_, err = s.ActivateExisting(ctx, ProviderGemini, nil)
		require.ErrorIs(t, err, ErrCredentialMissingSecret)

		active, err = s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOllama, active, "rejected activations must preserve prior active provider")
	})

	t.Run("file-direct and fallback modes activate existing records and honor cleanup errors", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file fallback is not applicable on Windows")
		}

		// File-direct mode.
		directPath := filepath.Join(t.TempDir(), "direct.json")
		direct := NewStore(StoreOptions{
			FilePath:        directPath,
			DisableKeychain: true,
			ForceFile:       true,
			WarnWriter:      io.Discard,
			GOOS:            "linux",
			Now:             func() time.Time { return now },
		})
		require.NoError(t, direct.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-open",
		}))
		require.NoError(t, direct.Set(ctx, Record{
			Provider: ProviderAnthropic,
			Kind:     KindAPIKey,
			APIKey:   "sk-ant",
			Model:    "claude-sonnet-4-5",
		}))
		rec, err := direct.ActivateExisting(ctx, ProviderAnthropic, strPtr("claude-haiku-4-5"))
		require.NoError(t, err)
		assert.Equal(t, "claude-haiku-4-5", rec.Model)
		assert.Equal(t, "sk-ant", rec.APIKey)
		active, err := direct.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderAnthropic, active)

		// Keyring-read failure falls back to file store seamlessly.
		fbPath := filepath.Join(t.TempDir(), "fb.json")
		fs := newFileStoreWithOS(fbPath, "linux")
		fs.now = func() time.Time { return now }
		require.NoError(t, fs.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-fb-open",
		}))
		brokenKR := NewMemoryKeyring()
		brokenKR.SetGetErr(errors.New("keyring locked"))
		fbStore := NewStore(StoreOptions{
			Keyring:    brokenKR,
			FilePath:   fbPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})
		rec, err = fbStore.ActivateExisting(ctx, ProviderOpenAI, strPtr("gpt-4.1-mini"))
		require.NoError(t, err)
		assert.Equal(t, "gpt-4.1-mini", rec.Model)
		assert.Equal(t, "sk-fb-open", rec.APIKey)
		active, err = fbStore.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)

		// Windows direct file store rejects activation.
		winStore := NewStore(StoreOptions{
			DisableKeychain: true,
			ForceFile:       true,
			GOOS:            "windows",
		})
		_, err = winStore.ActivateExisting(ctx, ProviderOpenAI, nil)
		require.ErrorIs(t, err, ErrWindowsFileFallbackUnsupported)
	})

	t.Run("atomic lock never clobbers concurrently rotated OAuth tokens", func(t *testing.T) {
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "credentials.json")
		lockPath := filepath.Join(t.TempDir(), "keyring.lock")
		s1 := NewStore(StoreOptions{
			Keyring:         kr,
			FilePath:        filePath,
			KeyringLockPath: lockPath,
			WarnWriter:      io.Discard,
			GOOS:            "darwin",
			Now:             func() time.Time { return now },
		})
		s2 := NewStore(StoreOptions{
			Keyring:         kr,
			FilePath:        filePath,
			KeyringLockPath: lockPath,
			WarnWriter:      io.Discard,
			GOOS:            "darwin",
			Now:             func() time.Time { return now.Add(time.Second) },
		})

		require.NoError(t, s1.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-open",
		}))
		require.NoError(t, s1.Set(ctx, Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "access-v1",
			RefreshToken: "refresh-v1",
			ExpiresAt:    now.Add(time.Hour),
		}))

		// Pause s1 right before acquiring the keyring shared lock; rotate ChatGPT
		// tokens via s2 while paused, then release s1 to verify ActivateExisting
		// reads and preserves the rotated tokens rather than a stale copy.
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		beforeKeyringSharedLock = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		t.Cleanup(func() { beforeKeyringSharedLock = nil })

		type actRes struct {
			rec Record
			err error
		}
		resCh := make(chan actRes, 1)
		go func() {
			rec, err := s1.ActivateExisting(ctx, ProviderChatGPT, strPtr("gpt-5-codex"))
			resCh <- actRes{rec: rec, err: err}
		}()

		<-entered
		require.NoError(t, s2.Set(ctx, Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "access-v2-rotated",
			RefreshToken: "refresh-v2-rotated",
			ExpiresAt:    now.Add(2 * time.Hour),
		}))
		close(release)

		res := <-resCh
		require.NoError(t, res.err)
		assert.Equal(t, "access-v2-rotated", res.rec.AccessToken)
		assert.Equal(t, "refresh-v2-rotated", res.rec.RefreshToken)
		assert.Equal(t, "gpt-5-codex", res.rec.Model)

		stored, err := s1.Get(ctx, ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "access-v2-rotated", stored.AccessToken)
		assert.Equal(t, "refresh-v2-rotated", stored.RefreshToken)
		assert.Equal(t, "gpt-5-codex", stored.Model)
		active, err := s1.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderChatGPT, active)
	})

	t.Run("concurrent ActivateExisting and Set race stress", func(t *testing.T) {
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "credentials.json")
		lockPath := filepath.Join(t.TempDir(), "keyring.lock")
		s := NewStore(StoreOptions{
			Keyring:         kr,
			FilePath:        filePath,
			KeyringLockPath: lockPath,
			WarnWriter:      io.Discard,
			GOOS:            "darwin",
			Now:             func() time.Time { return now },
		})
		require.NoError(t, s.Set(ctx, Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "access-init",
			RefreshToken: "refresh-init",
			ExpiresAt:    now.Add(time.Hour),
		}))
		require.NoError(t, s.Set(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-open",
		}))

		var wg sync.WaitGroup
		errs := make(chan error, 40)
		for i := range 20 {
			wg.Add(2)
			go func(iter int) {
				defer wg.Done()
				m := fmt.Sprintf("model-%d", iter)
				_, err := s.ActivateExisting(ctx, ProviderChatGPT, &m)
				if err != nil {
					errs <- err
				}
			}(i)
			go func(iter int) {
				defer wg.Done()
				err := s.Set(ctx, Record{
					Provider:     ProviderChatGPT,
					Kind:         KindOAuthPKCE,
					AccessToken:  fmt.Sprintf("access-%d", iter),
					RefreshToken: fmt.Sprintf("refresh-%d", iter),
					ExpiresAt:    now.Add(time.Hour),
				})
				if err != nil {
					errs <- err
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}

		stored, err := s.Get(ctx, ProviderChatGPT)
		require.NoError(t, err)
		assert.NotEmpty(t, stored.AccessToken)
		assert.NotEmpty(t, stored.RefreshToken)
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderChatGPT, active)
	})

	t.Run("refreshable OAuth PKCE record with past access-token ExpiresAt is not treated as expired (F2)", func(t *testing.T) {
		kr := NewMemoryKeyring()
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filepath.Join(t.TempDir(), "credentials.json"),
			WarnWriter: io.Discard,
			GOOS:       "darwin",
			Now:        func() time.Time { return now },
		})
		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-open",
		}))
		refreshable := Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "access-expired",
			RefreshToken: "refresh-valid",
			ClientID:     "client-id-1",
			ExpiresAt:    now.Add(-time.Hour),
		}
		assert.True(t, refreshable.CanRefresh())
		assert.False(t, refreshable.IsExpired(now))
		assert.False(t, refreshable.Redacted(now).Expired)

		require.NoError(t, s.Set(ctx, refreshable))
		before, err := s.Get(ctx, ProviderChatGPT)
		require.NoError(t, err)

		// Pure switch preserves WriteID (F3) and succeeds despite past access-token ExpiresAt.
		activated, err := s.ActivateExisting(ctx, ProviderChatGPT, nil)
		require.NoError(t, err)
		assert.Equal(t, ProviderChatGPT, activated.Provider)
		assert.Equal(t, "refresh-valid", activated.RefreshToken)
		after, err := s.Get(ctx, ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, before.WriteID, after.WriteID, "unchanged keyring activation must preserve WriteID")

		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderChatGPT, active)
	})

	t.Run("fallback file read-to-retire holds file lock so concurrent FileStore.Set tokens remain authoritative (F4)", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file fallback is not applicable on Windows")
		}
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "credentials.json")
		lockPath := filepath.Join(t.TempDir(), "keyring.lock")
		fs := newFileStoreWithOS(filePath, "linux")
		fs.now = func() time.Time { return now }

		// Seed older copy in keyring and newer authoritative copy in fallback file.
		s := NewStore(StoreOptions{
			Keyring:         kr,
			FilePath:        filePath,
			KeyringLockPath: lockPath,
			WarnWriter:      io.Discard,
			GOOS:            "linux",
			Now:             func() time.Time { return now },
		})
		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "access-v0",
			RefreshToken: "refresh-v0",
			ClientID:     "cid",
			ExpiresAt:    now.Add(time.Hour),
		}))
		require.NoError(t, fs.Set(ctx, Record{
			Provider:          ProviderChatGPT,
			Kind:              KindOAuthPKCE,
			AccessToken:       "access-v1",
			RefreshToken:      "refresh-v1",
			ClientID:          "cid",
			ExpiresAt:         now.Add(time.Hour),
			WriteSeq:          2,
			WriteID:           "file-v1",
			SupersedesKeyring: true,
		}))

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		beforeActivateKeyringCommit = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		t.Cleanup(func() { beforeActivateKeyringCommit = nil })

		actDone := make(chan error, 1)
		go func() {
			_, actErr := s.ActivateExisting(ctx, ProviderChatGPT, strPtr("gpt-5-codex"))
			actDone <- actErr
		}()

		<-entered
		// Start concurrent FileStore.Set rotating tokens while ActivateExisting is mid-commit.
		// Because ActivateExisting holds the file lock, FileStore.Set waits until retire finishes,
		// then writes v2-rotated with a higher sequence that stays authoritative.
		setDone := make(chan error, 1)
		go func() {
			setDone <- fs.Set(ctx, Record{
				Provider:          ProviderChatGPT,
				Kind:              KindOAuthPKCE,
				AccessToken:       "access-v2-rotated",
				RefreshToken:      "refresh-v2-rotated",
				ClientID:          "cid",
				ExpiresAt:         now.Add(2 * time.Hour),
				WriteSeq:          5,
				WriteID:           "file-v2",
				SupersedesKeyring: true,
			})
		}()

		select {
		case err := <-setDone:
			t.Fatalf("FileStore.Set completed while ActivateExisting held file lock (err=%v)", err)
		case <-time.After(30 * time.Millisecond):
		}

		close(release)
		require.NoError(t, <-actDone)
		require.NoError(t, <-setDone)

		got, err := s.Get(ctx, ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "access-v2-rotated", got.AccessToken, "concurrent FileStore.Set rotated tokens must remain authoritative")
		assert.Equal(t, "refresh-v2-rotated", got.RefreshToken)
	})

	t.Run("file-direct ActivateExisting preserves SupersedesKeyring and ActiveSupersedesKeyring across keyring recovery (F5)", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file fallback is not applicable on Windows")
		}
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "credentials.json")
		lockPath := filepath.Join(t.TempDir(), "keyring.lock")

		// Seed keyring with high sequence numbers (seq 10) for Anthropic active and OpenAI old key.
		require.NoError(t, kr.Set(ServiceName, keyringIndexUser, `{"providers":["anthropic","openai"]}`))
		require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderOpenAI), `{"provider":"openai","kind":"api_key","api_key":"sk-stale-keyring","model":"gpt-4o-old","write_seq":10,"written_at":"2026-05-01T10:00:00Z","updated_at":"2026-05-01T10:00:00Z"}`))
		require.NoError(t, kr.Set(ServiceName, providerKeyringUser(ProviderAnthropic), `{"provider":"anthropic","kind":"api_key","api_key":"sk-ant-old","write_seq":10,"written_at":"2026-05-01T10:00:00Z","updated_at":"2026-05-01T10:00:00Z"}`))
		require.NoError(t, kr.Set(ServiceName, keyringActiveUser, `{"provider":"anthropic","active_seq":10,"updated_at":"2026-05-01T10:00:00Z"}`))

		// Write superseding fallback file record (seq 1, SupersedesKeyring: true) and active (seq 1, ActiveSupersedesKeyring: true).
		fs := newFileStoreWithOS(filePath, "linux")
		fs.now = func() time.Time { return now }
		require.NoError(t, fs.setActiveRecordWithMeta(ctx, Record{
			Provider:          ProviderOpenAI,
			Kind:              KindAPIKey,
			APIKey:            "sk-fresh-fallback",
			Model:             "gpt-4.1-mini",
			WriteSeq:          1,
			WriteID:           "fb-rec-1",
			SupersedesKeyring: true,
			WrittenAt:         now,
			UpdatedAt:         now,
		}, fileActiveMeta{
			Provider:          ProviderOpenAI,
			UpdatedAt:         now,
			Seq:               1,
			WriteID:           "fb-act-1",
			SupersedesKeyring: true,
		}))

		// Now run file-direct ActivateExisting (e.g., ITEMIZE_DISABLE_KEYCHAIN=1) updating model.
		direct := NewStore(StoreOptions{
			FilePath:        filePath,
			DisableKeychain: true,
			ForceFile:       true,
			WarnWriter:      io.Discard,
			GOOS:            "linux",
			Now:             func() time.Time { return now.Add(time.Minute) },
		})
		_, err := direct.ActivateExisting(ctx, ProviderOpenAI, strPtr("gpt-4.1"))
		require.NoError(t, err)

		// When normal keyring access resumes, fallback record and active selection must still beat seq-10 keyring.
		recovered := NewStore(StoreOptions{
			Keyring:         kr,
			FilePath:        filePath,
			KeyringLockPath: lockPath,
			WarnWriter:      io.Discard,
			GOOS:            "linux",
			Now:             func() time.Time { return now.Add(2 * time.Minute) },
		})
		got, err := recovered.Get(ctx, ProviderOpenAI)
		require.NoError(t, err)
		assert.Equal(t, "sk-fresh-fallback", got.APIKey)
		assert.Equal(t, "gpt-4.1", got.Model)
		active, err := recovered.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)
	})

	t.Run("keyring write failure fallback keeps file lock held so concurrent FileStore.Set tokens remain authoritative", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file fallback is not applicable on Windows")
		}
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "credentials.json")
		lockPath := filepath.Join(t.TempDir(), "keyring.lock")
		fs := newFileStoreWithOS(filePath, "linux")
		fs.now = func() time.Time { return now }

		s := NewStore(StoreOptions{
			Keyring:         kr,
			FilePath:        filePath,
			KeyringLockPath: lockPath,
			WarnWriter:      io.Discard,
			GOOS:            "linux",
			Now:             func() time.Time { return now },
		})
		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "access-v1",
			RefreshToken: "refresh-v1",
			ClientID:     "cid",
			ExpiresAt:    now.Add(time.Hour),
		}))

		// Inject keyring Set failure so ActivateExisting falls back to file persistence
		// while holding s.file.lockExclusive().
		kr.SetSetErr(errors.New("keyring write denied"))

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		beforeActivateKeyringCommit = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		t.Cleanup(func() { beforeActivateKeyringCommit = nil })

		actDone := make(chan error, 1)
		go func() {
			_, actErr := s.ActivateExisting(ctx, ProviderChatGPT, strPtr("gpt-5-codex"))
			actDone <- actErr
		}()

		<-entered
		setDone := make(chan error, 1)
		go func() {
			setDone <- fs.Set(ctx, Record{
				Provider:          ProviderChatGPT,
				Kind:              KindOAuthPKCE,
				AccessToken:       "access-v2-rotated",
				RefreshToken:      "refresh-v2-rotated",
				ClientID:          "cid",
				ExpiresAt:         now.Add(2 * time.Hour),
				WriteSeq:          5,
				WriteID:           "file-v2",
				SupersedesKeyring: true,
			})
		}()

		select {
		case err := <-setDone:
			t.Fatalf("FileStore.Set completed while ActivateExisting held file lock during fallback (err=%v)", err)
		case <-time.After(30 * time.Millisecond):
		}

		close(release)
		require.NoError(t, <-actDone)
		require.NoError(t, <-setDone)

		kr.SetSetErr(nil)
		got, err := s.Get(ctx, ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "access-v2-rotated", got.AccessToken)
		assert.Equal(t, "refresh-v2-rotated", got.RefreshToken)
	})

	t.Run("unchanged keyring activation handles missing index, index/active write failures, and Windows error paths", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file fallback is not applicable on Windows")
		}
		// 1) Unchanged keyring record not yet in index: adds to index and falls back cleanly if active save fails.
		kr1 := NewMemoryKeyring()
		require.NoError(t, kr1.Set(ServiceName, providerKeyringUser(ProviderOpenAI), `{"provider":"openai","kind":"api_key","api_key":"sk-unindexed","model":"gpt-4.1","write_id":"w-orig","updated_at":"2026-05-01T12:00:00Z"}`))
		file1 := filepath.Join(t.TempDir(), "fb1.json")
		actErr := errors.New("active write blocked")
		s1 := NewStore(StoreOptions{
			Keyring:    &failUserSetKeyring{Keyring: kr1, failUser: keyringActiveUser, failErr: actErr},
			FilePath:   file1,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})
		rec, err := s1.ActivateExisting(ctx, ProviderOpenAI, nil)
		require.NoError(t, err)
		assert.Equal(t, "sk-unindexed", rec.APIKey)
		// Index rollback restored empty index; fallback file holds active selection.
		active, err := s1.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)

		// 2) Unchanged keyring record when index save fails -> falls back cleanly to file.
		kr2 := NewMemoryKeyring()
		require.NoError(t, kr2.Set(ServiceName, providerKeyringUser(ProviderOpenAI), `{"provider":"openai","kind":"api_key","api_key":"sk-idx-fail","updated_at":"2026-05-01T12:00:00Z"}`))
		file2 := filepath.Join(t.TempDir(), "fb2.json")
		s2 := NewStore(StoreOptions{
			Keyring:    &failUserSetKeyring{Keyring: kr2, failUser: keyringIndexUser, failErr: errors.New("index write blocked")},
			FilePath:   file2,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})
		rec, err = s2.ActivateExisting(ctx, ProviderOpenAI, nil)
		require.NoError(t, err)
		assert.Equal(t, "sk-idx-fail", rec.APIKey)
		active, err = s2.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active)

		// 3) Unchanged keyring record on Windows when index or active save fails -> returns error (no file fallback).
		krWin := NewMemoryKeyring()
		require.NoError(t, krWin.Set(ServiceName, providerKeyringUser(ProviderOpenAI), `{"provider":"openai","kind":"api_key","api_key":"sk-win","updated_at":"2026-05-01T12:00:00Z"}`))
		winIdxErr := errors.New("win index fail")
		sWinIdx := NewStore(StoreOptions{
			Keyring:    &failUserSetKeyring{Keyring: krWin, failUser: keyringIndexUser, failErr: winIdxErr},
			GOOS:       "windows",
			WarnWriter: io.Discard,
			Now:        func() time.Time { return now },
		})
		_, err = sWinIdx.ActivateExisting(ctx, ProviderOpenAI, nil)
		require.ErrorIs(t, err, winIdxErr)

		require.NoError(t, krWin.Set(ServiceName, keyringIndexUser, `{"providers":["openai"]}`))
		winActErr := errors.New("win active fail")
		sWinAct := NewStore(StoreOptions{
			Keyring:    &failUserSetKeyring{Keyring: krWin, failUser: keyringActiveUser, failErr: winActErr},
			GOOS:       "windows",
			WarnWriter: io.Discard,
			Now:        func() time.Time { return now },
		})
		_, err = sWinAct.ActivateExisting(ctx, ProviderOpenAI, nil)
		require.ErrorIs(t, err, winActErr)

		// 4) Tombstoned keyring record in ActivateExisting reconciles without deadlocking file lock and returns ErrNotFound.
		krTomb := NewMemoryKeyring()
		fileTomb := filepath.Join(t.TempDir(), "tomb.json")
		sTomb := NewStore(StoreOptions{
			Keyring:    krTomb,
			FilePath:   fileTomb,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})
		require.NoError(t, sTomb.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-tomb",
		}))
		// Simulate offline delete writing a tombstone in fallback file while keyring still has stale entry.
		fsTomb := newFileStoreWithOS(fileTomb, "linux")
		fsTomb.now = func() time.Time { return now.Add(time.Minute) }
		require.NoError(t, fsTomb.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "sk-tomb"}))
		handled, tombErr := fsTomb.deleteAndTombstoneIfPresentUnlocked(ProviderOpenAI, now.Add(2*time.Minute))
		require.NoError(t, tombErr)
		require.True(t, handled)
		_, err = sTomb.ActivateExisting(ctx, ProviderOpenAI, nil)
		require.ErrorIs(t, err, ErrNotFound)
	})
}

func TestStore_UpdateExisting(t *testing.T) {
	testenv.Isolate(t)
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("atomic update in keyring, file-direct, fallback, error paths, and concurrency with ActivateExisting", func(t *testing.T) {
		kr := NewMemoryKeyring()
		filePath := filepath.Join(t.TempDir(), "creds.json")
		s := NewStore(StoreOptions{
			Keyring:    kr,
			FilePath:   filePath,
			WarnWriter: io.Discard,
			GOOS:       "darwin",
			Now:        func() time.Time { return now },
		})

		require.NoError(t, s.SetActiveRecord(ctx, Record{
			Provider: ProviderOpenAI,
			Kind:     KindAPIKey,
			APIKey:   "sk-active",
		}))
		require.NoError(t, s.Set(ctx, Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "tok-1",
			RefreshToken: "ref-1",
			ClientID:     "client-1",
			Model:        "gpt-5-mini",
			ExpiresAt:    now.Add(time.Hour),
		}))

		// Validation / not-found / callback error / canceled ctx leave store intact.
		_, err := s.UpdateExisting(ctx, " ", func(cur Record) (Record, error) { return cur, nil })
		require.Error(t, err)
		_, err = s.UpdateExisting(ctx, ProviderChatGPT, nil)
		require.Error(t, err)
		_, err = s.UpdateExisting(ctx, ProviderGemini, func(cur Record) (Record, error) { return cur, nil })
		require.ErrorIs(t, err, ErrNotFound)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err = s.UpdateExisting(cctx, ProviderChatGPT, func(cur Record) (Record, error) { return cur, nil })
		require.ErrorIs(t, err, context.Canceled)

		cbErr := errors.New("token identity mismatch")
		_, err = s.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) {
			cur.AccessToken = "should-not-save"
			return cur, cbErr
		})
		require.ErrorIs(t, err, cbErr)
		got, err := s.Get(ctx, ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "tok-1", got.AccessToken)

		// Successful keyring UpdateExisting preserves active provider and merges fields atomically.
		updated, err := s.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) {
			cur.AccessToken = "tok-2"
			cur.RefreshToken = "ref-2"
			return cur, nil
		})
		require.NoError(t, err)
		assert.Equal(t, "tok-2", updated.AccessToken)
		assert.Equal(t, "gpt-5-mini", updated.Model)
		active, err := s.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, ProviderOpenAI, active, "UpdateExisting must not alter active provider")

		// Concurrent ActivateExisting (model updates) + UpdateExisting (token rotation) never lose either edit.
		var wg sync.WaitGroup
		wg.Add(2)
		var rotErr, actErr error
		go func() {
			defer wg.Done()
			_, rotErr = s.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) {
				cur.AccessToken = "tok-rotated-race"
				cur.RefreshToken = "ref-rotated-race"
				return cur, nil
			})
		}()
		go func() {
			defer wg.Done()
			m := "gpt-5-codex"
			_, actErr = s.ActivateExisting(ctx, ProviderChatGPT, &m)
		}()
		wg.Wait()
		require.NoError(t, rotErr)
		require.NoError(t, actErr)

		merged, err := s.Get(ctx, ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "tok-rotated-race", merged.AccessToken)
		assert.Equal(t, "ref-rotated-race", merged.RefreshToken)
		assert.Equal(t, "gpt-5-codex", merged.Model)

		// File-direct store path.
		directPath := filepath.Join(t.TempDir(), "direct.json")
		direct := NewStore(StoreOptions{
			FilePath:        directPath,
			DisableKeychain: true,
			ForceFile:       true,
			GOOS:            "linux",
			Now:             func() time.Time { return now },
		})
		require.NoError(t, direct.Set(ctx, Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "direct-1",
			RefreshToken: "direct-ref-1",
		}))
		dUpd, err := direct.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) {
			cur.AccessToken = "direct-2"
			return cur, nil
		})
		require.NoError(t, err)
		assert.Equal(t, "direct-2", dUpd.AccessToken)

		// Keyring Set failure falls back to file while keeping file lock held.
		fbPath := filepath.Join(t.TempDir(), "fb.json")
		krFB := NewMemoryKeyring()
		sSeed := NewStore(StoreOptions{
			Keyring:    krFB,
			FilePath:   fbPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now },
		})
		require.NoError(t, sSeed.Set(ctx, Record{
			Provider:     ProviderChatGPT,
			Kind:         KindOAuthPKCE,
			AccessToken:  "kr-tok-1",
			RefreshToken: "kr-ref-1",
			Model:        "gpt-5-mini",
		}))
		sFailSet := NewStore(StoreOptions{
			Keyring:    &failUserSetKeyring{Keyring: krFB, failUser: providerKeyringUser(ProviderChatGPT), failErr: errors.New("keyring read-only")},
			FilePath:   fbPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now.Add(time.Minute) },
		})
		fbRec, err := sFailSet.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) {
			cur.AccessToken = "fb-tok-2"
			return cur, nil
		})
		require.NoError(t, err)
		assert.Equal(t, "fb-tok-2", fbRec.AccessToken)
		gotFB, infoFB, err := sSeed.GetWithInfo(ctx, ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, BackendFile, infoFB.Backend)
		assert.Equal(t, "fb-tok-2", gotFB.AccessToken)

		// Keyring Get failure falls back to updateExistingInFileLocked and stamps SupersedesKeyring.
		sFailGet := NewStore(StoreOptions{
			Keyring:    &failUserGetKeyring{Keyring: NewMemoryKeyring(), failUser: providerKeyringUser(ProviderChatGPT), failErr: errors.New("keychain locked")},
			FilePath:   fbPath,
			WarnWriter: io.Discard,
			GOOS:       "linux",
			Now:        func() time.Time { return now.Add(2 * time.Minute) },
		})
		fbRec2, err := sFailGet.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) {
			cur.AccessToken = "fb-tok-3"
			return cur, nil
		})
		require.NoError(t, err)
		assert.Equal(t, "fb-tok-3", fbRec2.AccessToken)
		assert.True(t, fbRec2.SupersedesKeyring)

		// Windows without file fallback returns ErrWindowsFileFallbackUnsupported when keyring fails.
		winFail := NewStore(StoreOptions{
			Keyring:    &failUserGetKeyring{Keyring: NewMemoryKeyring(), failUser: providerKeyringUser(ProviderChatGPT), failErr: errors.New("win cred manager unavailable")},
			GOOS:       "windows",
			WarnWriter: io.Discard,
			Now:        func() time.Time { return now },
		})
		_, err = winFail.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) { return cur, nil })
		require.Error(t, err)
	})
}
