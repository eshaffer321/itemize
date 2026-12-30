package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultCredentialsPath(t *testing.T) {
	t.Run("uses override env var", func(t *testing.T) {
		base := t.TempDir()
		raw := base + string(os.PathSeparator) + "custom-dir" + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "creds.json"
		expected := filepath.Join(base, "creds.json")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", raw)
		p, err := DefaultCredentialsPath()
		require.NoError(t, err)
		assert.Equal(t, expected, p)
	})

	t.Run("defaults to ~/.itemize/credentials.json", func(t *testing.T) {
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", "")
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		p, err := DefaultCredentialsPath()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, ".itemize", "credentials.json"), p)
	})
}

func TestFileStore_PermissionsAndPersistence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not applicable on Windows")
	}

	dir := filepath.Join(t.TempDir(), "nested", "itemize")
	path := filepath.Join(dir, "credentials.json")
	fs := NewFileStore(path)

	ctx := t.Context()
	require.NoError(t, fs.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-super-secret-value",
		Model:    "gpt-6-luna",
	}))

	dirInfo, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	fileInfo, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())

	got, err := fs.Get(ctx, ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, "sk-super-secret-value", got.APIKey)
	assert.Equal(t, "gpt-6-luna", got.Model)

	active, err := fs.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderOpenAI, active)

	info := fs.Info(ctx)
	assert.Equal(t, BackendFile, info.Backend)
	assert.Equal(t, BackendFile, fs.BackendName())
	assert.Equal(t, path, info.Path)

	// Missing provider and Delete non-existent
	_, err = fs.Get(ctx, "missing")
	assert.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, fs.Delete(ctx, "missing"))
	require.NoError(t, fs.Delete(ctx, ""))

	// List returns sorted redacted items without secrets
	require.NoError(t, fs.Set(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "sk-ant"}))
	list, err := fs.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, ProviderAnthropic, list[0].Provider)
	assert.Equal(t, ProviderOpenAI, list[1].Provider)

	// StatusSnapshot returns file backend metadata, sorted redacted credentials, and active provider.
	snapInfo, snapCreds, snapActive, err := fs.StatusSnapshot(ctx)
	require.NoError(t, err)
	assert.Equal(t, BackendFile, snapInfo.Backend)
	assert.Equal(t, path, snapInfo.Path)
	assert.Equal(t, ProviderOpenAI, snapActive)
	require.Len(t, snapCreds, 2)
	assert.Equal(t, ProviderAnthropic, snapCreds[0].Provider)
	assert.True(t, snapCreds[0].HasSecret)
	assert.Equal(t, ProviderOpenAI, snapCreds[1].Provider)
	assert.True(t, snapCreds[1].HasSecret)

	// Corrupt JSON returns error cleanly
	require.NoError(t, os.WriteFile(path, []byte("{not-json"), 0o600))
	_, err = fs.Get(ctx, ProviderOpenAI)
	assert.Error(t, err)
	_, err = fs.List(ctx)
	assert.Error(t, err)
	_, err = fs.GetActive(ctx)
	assert.Error(t, err)
	_, _, _, err = fs.StatusSnapshot(ctx)
	assert.Error(t, err)
}

func TestFileStore_PreExistingDirPermissionsPreserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not applicable on Windows")
	}

	existingDir := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.MkdirAll(existingDir, 0o755))
	require.NoError(t, os.Chmod(existingDir, 0o755))

	credPath := filepath.Join(existingDir, "credentials.json")
	fs := NewFileStore(credPath)
	require.NoError(t, fs.Set(t.Context(), Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-existing-dir",
	}))

	dirInfo, err := os.Stat(existingDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), dirInfo.Mode().Perm())

	fileInfo, err := os.Stat(credPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
}

func TestFileStore_ConcurrentInstancesSerializeWrites(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file fallback is not applicable on Windows")
	}

	credPath := filepath.Join(t.TempDir(), "credentials.json")
	f1 := NewFileStore(credPath)
	f2 := NewFileStore(credPath)
	ctx := t.Context()

	var err1, err2 error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		err1 = f1.Set(ctx, Record{Provider: ProviderOpenAI, Kind: KindAPIKey, APIKey: "k1"})
	}()
	go func() {
		defer wg.Done()
		err2 = f2.Set(ctx, Record{Provider: ProviderAnthropic, Kind: KindAPIKey, APIKey: "k2"})
	}()
	wg.Wait()
	require.NoError(t, err1)
	require.NoError(t, err2)

	list, err := f1.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
}

func TestFileStore_WindowsUnsupported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	fs := newFileStoreWithOS(path, "windows")

	ctx := t.Context()
	err := fs.Set(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-secret",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrWindowsFileFallbackUnsupported)

	_, statErr := os.Stat(path)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestStageFileAtomicAndWriteFileAtomic(t *testing.T) {
	t.Run("StageFileAtomic creates missing parent dir and writes 0600 temp file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nested", "creds")
		tmpPath, err := StageFileAtomic(dir, []byte("secret-payload"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Remove(tmpPath) })

		assert.Equal(t, dir, filepath.Dir(tmpPath))
		got, err := os.ReadFile(tmpPath)
		require.NoError(t, err)
		assert.Equal(t, "secret-payload", string(got))

		if runtime.GOOS != "windows" {
			info, err := os.Stat(tmpPath)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			dirInfo, err := os.Stat(dir)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
		}
	})

	t.Run("WriteFileAtomic writes atomically and cleans up staged temp file when rename fails", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "tokens.json")
		require.NoError(t, WriteFileAtomic(target, []byte(`{"v":1}`)))
		got, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, `{"v":1}`, string(got))

		// Renaming a regular temp file over a non-empty directory fails on all OSes;
		// verify the error propagates and no .credentials-*.tmp file is leaked.
		blockingDir := filepath.Join(dir, "blocking-dir")
		require.NoError(t, os.MkdirAll(blockingDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(blockingDir, "keep"), []byte("x"), 0o600))

		err = WriteFileAtomic(blockingDir, []byte(`{"v":2}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "replace credentials file")

		matches, globErr := filepath.Glob(filepath.Join(dir, ".credentials-*.tmp"))
		require.NoError(t, globErr)
		assert.Empty(t, matches, "WriteFileAtomic must remove staged temp file when rename fails")
	})
}

func TestFileStore_ActivateExisting(t *testing.T) {
	testenv.Isolate(t)
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file fallback is not applicable on Windows")
	}

	ctx := t.Context()
	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	strPtr := func(s string) *string { return &s }

	credPath := filepath.Join(t.TempDir(), "credentials.json")
	f1 := NewFileStore(credPath)
	f1.now = func() time.Time { return now }
	f2 := NewFileStore(credPath)
	f2.now = func() time.Time { return now.Add(time.Second) }

	// Missing file returns ErrNotFound without creating the file.
	_, err := f1.ActivateExisting(ctx, ProviderOpenAI, nil)
	require.ErrorIs(t, err, ErrNotFound)
	_, statErr := os.Stat(credPath)
	assert.ErrorIs(t, statErr, os.ErrNotExist)

	require.NoError(t, f1.SetActiveRecord(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-open",
		Model:    "gpt-4o-mini",
	}))
	require.NoError(t, f1.Set(ctx, Record{
		Provider:     ProviderChatGPT,
		Kind:         KindOAuthPKCE,
		AccessToken:  "tok-1",
		RefreshToken: "ref-1",
		ExpiresAt:    now.Add(time.Hour),
		WriteID:      "write-id-seed-1",
		WriteSeq:     7,
	}))
	require.NoError(t, f1.Set(ctx, Record{
		Provider: ProviderLMStudio,
		Kind:     KindLocal,
		BaseURL:  "http://127.0.0.1:1234/v1",
		Model:    "qwen2.5",
	}))

	// Local provider rejects empty model override.
	_, err = f1.ActivateExisting(ctx, ProviderLMStudio, strPtr(" "))
	require.ErrorIs(t, err, ErrLocalModelRequired)
	active, err := f1.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderOpenAI, active)

	// Pure activation without model change preserves non-empty WriteID and non-zero WriteSeq (F3).
	beforeChat, err := f1.Get(ctx, ProviderChatGPT)
	require.NoError(t, err)
	require.Equal(t, "write-id-seed-1", beforeChat.WriteID, "fixture must seed a non-empty WriteID")
	require.Equal(t, uint64(7), beforeChat.WriteSeq, "fixture must seed a non-zero WriteSeq")
	_, err = f1.ActivateExisting(ctx, ProviderChatGPT, nil)
	require.NoError(t, err)
	afterChat, err := f1.Get(ctx, ProviderChatGPT)
	require.NoError(t, err)
	assert.Equal(t, "write-id-seed-1", afterChat.WriteID, "unchanged activation must preserve WriteID")
	assert.Equal(t, uint64(7), afterChat.WriteSeq, "unchanged activation must preserve WriteSeq")

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 10 {
		wg.Add(2)
		go func(iter int) {
			defer wg.Done()
			m := "gpt-5-codex"
			if iter%2 == 1 {
				m = ""
			}
			_, actErr := f1.ActivateExisting(ctx, ProviderChatGPT, &m)
			if actErr != nil {
				errs <- actErr
			}
		}(i)
		go func(iter int) {
			defer wg.Done()
			setErr := f2.Set(ctx, Record{
				Provider:     ProviderChatGPT,
				Kind:         KindOAuthPKCE,
				AccessToken:  "tok-rotated",
				RefreshToken: "ref-rotated",
				ExpiresAt:    now.Add(2 * time.Hour),
			})
			if setErr != nil {
				errs <- setErr
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}

	got, err := f1.Get(ctx, ProviderChatGPT)
	require.NoError(t, err)
	assert.Equal(t, "tok-rotated", got.AccessToken)
	assert.Equal(t, "ref-rotated", got.RefreshToken)
	active, err = f1.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, ProviderChatGPT, active)

	// Windows unsupported check for ActivateExisting and UpdateExisting.
	winFS := newFileStoreWithOS(filepath.Join(t.TempDir(), "win.json"), "windows")
	_, err = winFS.ActivateExisting(ctx, ProviderOpenAI, nil)
	require.ErrorIs(t, err, ErrWindowsFileFallbackUnsupported)
	_, err = winFS.UpdateExisting(ctx, ProviderOpenAI, func(cur Record) (Record, error) { return cur, nil })
	require.ErrorIs(t, err, ErrWindowsFileFallbackUnsupported)

	// UpdateExisting atomically updates an existing record without changing the active provider.
	_, err = f1.UpdateExisting(ctx, " ", func(cur Record) (Record, error) { return cur, nil })
	require.Error(t, err)
	_, err = f1.UpdateExisting(ctx, ProviderChatGPT, nil)
	require.Error(t, err)
	_, err = f1.UpdateExisting(ctx, ProviderGemini, func(cur Record) (Record, error) { return cur, nil })
	require.ErrorIs(t, err, ErrNotFound)

	cbErr := errors.New("abort update")
	_, err = f1.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) {
		cur.AccessToken = "must-not-persist"
		return cur, cbErr
	})
	require.ErrorIs(t, err, cbErr)
	unchanged, err := f1.Get(ctx, ProviderChatGPT)
	require.NoError(t, err)
	assert.NotEqual(t, "must-not-persist", unchanged.AccessToken)

	activeBefore, err := f1.GetActive(ctx)
	require.NoError(t, err)
	updated, err := f1.UpdateExisting(ctx, ProviderChatGPT, func(cur Record) (Record, error) {
		cur.AccessToken = "tok-updated-atomic"
		cur.RefreshToken = "ref-updated-atomic"
		return cur, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "tok-updated-atomic", updated.AccessToken)
	assert.NotEmpty(t, updated.WriteID)
	activeAfter, err := f1.GetActive(ctx)
	require.NoError(t, err)
	assert.Equal(t, activeBefore, activeAfter, "UpdateExisting must not change active provider")
}
