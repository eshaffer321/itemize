package credentials

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultHostIDPath(t *testing.T) {
	t.Run("honors ITEMIZE_AUTH_DIR", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("ITEMIZE_AUTH_DIR", dir)
		p, err := DefaultHostIDPath()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "chatgpt-host.json"), p)
	})

	t.Run("defaults to ~/.itemize/auth/chatgpt-host.json", func(t *testing.T) {
		t.Setenv("ITEMIZE_AUTH_DIR", "")
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		p, err := DefaultHostIDPath()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, ".itemize", "auth", "chatgpt-host.json"), p)
	})
}

func TestLoadOrCreateHostID_PersistsAcrossCallsAndLogout(t *testing.T) {
	authDir := filepath.Join(t.TempDir(), "auth")
	hostPath := filepath.Join(authDir, "chatgpt-host.json")

	id1, err := LoadOrCreateHostID(hostPath)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(id1, "urn:uuid:"), "expected urn:uuid: prefix, got %q", id1)

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(authDir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

		fileInfo, err := os.Stat(hostPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
	}

	// Second load returns identical ID.
	id2, err := LoadOrCreateHostID(hostPath)
	require.NoError(t, err)
	assert.Equal(t, id1, id2)

	// Store.Delete on chatgpt must preserve chatgpt-host.json even when ITEMIZE_AUTH_DIR is configured.
	t.Setenv("ITEMIZE_AUTH_DIR", authDir)
	store := NewStore(StoreOptions{
		Keyring:  NewMemoryKeyring(),
		FilePath: filepath.Join(t.TempDir(), "credentials.json"),
		GOOS:     "darwin",
	})
	ctx := t.Context()
	require.NoError(t, store.Set(ctx, Record{
		Provider:    ProviderChatGPT,
		Kind:        KindOAuthPKCE,
		AccessToken: "tok",
	}))
	require.NoError(t, store.Delete(ctx, ProviderChatGPT))

	id3, err := LoadOrCreateHostID("")
	require.NoError(t, err)
	assert.Equal(t, id1, id3)

	// Nonregular path (directory) is rejected before reading.
	_, err = LoadOrCreateHostID(authDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")

	// Empty JSON object does not silently return an unpersisted ID
	require.NoError(t, os.WriteFile(hostPath, []byte("{}\n"), 0o600))
	_, err = LoadOrCreateHostID(hostPath)
	assert.Error(t, err)

	// Corrupt host file returns parse error
	require.NoError(t, os.WriteFile(hostPath, []byte("{"), 0o600))
	_, err = LoadOrCreateHostID(hostPath)
	assert.Error(t, err)

	// Invalid UUID suffix rejects without overwriting the file.
	invalidContent := `{"host_id":"urn:uuid:not-a-uuid"}` + "\n"
	require.NoError(t, os.WriteFile(hostPath, []byte(invalidContent), 0o600))
	_, err = LoadOrCreateHostID(hostPath)
	assert.Error(t, err)
	rawAfter, readErr := os.ReadFile(hostPath)
	require.NoError(t, readErr)
	assert.Equal(t, invalidContent, string(rawAfter))
}

func TestLoadOrCreateHostID_ConcurrentCreateIfAbsent(t *testing.T) {
	hostPath := filepath.Join(t.TempDir(), "auth", "chatgpt-host.json")
	const workers = 8
	ids := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			ids[idx], errs[idx] = LoadOrCreateHostID(hostPath)
		}()
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
	}
	for i := 1; i < workers; i++ {
		assert.Equal(t, ids[0], ids[i])
	}
	persisted, err := LoadOrCreateHostID(hostPath)
	require.NoError(t, err)
	assert.Equal(t, ids[0], persisted)
}
