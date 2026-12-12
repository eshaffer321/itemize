//go:build !windows

package browserauth

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCleanStaleChromiumSingletons_UnixBehavior(t *testing.T) {
	t.Run("regular file SingletonLock returns nil via errors.Is EINVAL", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SingletonLock"), []byte("not-a-symlink"), 0o600))
		require.NoError(t, CleanStaleChromiumSingletons(dir))
		assert.FileExists(t, filepath.Join(dir, "SingletonLock"))
	})

	t.Run("removes markers for dead PID and keeps markers for live PID", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Symlink("host-999999", filepath.Join(dir, "SingletonLock")))
		require.NoError(t, os.Symlink("/tmp/sock", filepath.Join(dir, "SingletonSocket")))
		require.NoError(t, os.Symlink("cookie", filepath.Join(dir, "SingletonCookie")))

		orig := chromiumProcessExists
		chromiumProcessExists = func(pid int) bool { return pid == 12345 }
		t.Cleanup(func() { chromiumProcessExists = orig })

		require.NoError(t, CleanStaleChromiumSingletons(dir))
		assert.NoFileExists(t, filepath.Join(dir, "SingletonLock"))
		assert.NoFileExists(t, filepath.Join(dir, "SingletonSocket"))
		assert.NoFileExists(t, filepath.Join(dir, "SingletonCookie"))

		require.NoError(t, os.Symlink("host-12345", filepath.Join(dir, "SingletonLock")))
		require.NoError(t, CleanStaleChromiumSingletons(dir))
		assert.FileExists(t, filepath.Join(dir, "SingletonLock"))
	})

	t.Run("processExists detects current process and rejects non-positive PIDs", func(t *testing.T) {
		assert.True(t, processExists(os.Getpid()))
		assert.False(t, processExists(0))
		assert.False(t, processExists(-1))
	})
}
