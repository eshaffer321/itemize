package credentials

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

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
	require.NoError(t, fs.Set(ctx, Record{
		Provider: ProviderOpenAI,
		Kind:     KindAPIKey,
		APIKey:   "sk-super-secret-value",
		Model:    "gpt-6-luna",
	}))
	require.NoError(t, fs.SetActive(ctx, ProviderOpenAI))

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

	// Corrupt JSON returns error cleanly
	require.NoError(t, os.WriteFile(path, []byte("{not-json"), 0o600))
	_, err = fs.Get(ctx, ProviderOpenAI)
	assert.Error(t, err)
	_, err = fs.List(ctx)
	assert.Error(t, err)
	_, err = fs.GetActive(ctx)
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
