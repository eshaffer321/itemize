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

	t.Run("removes markers for local dead PID and preserves live, foreign-host, and overflow PID markers", func(t *testing.T) {
		origExists := chromiumProcessExists
		origHost := chromiumLocalHostname
		chromiumProcessExists = func(pid int) bool { return pid == 12345 }
		chromiumLocalHostname = func() (string, error) { return "localbox", nil }
		t.Cleanup(func() {
			chromiumProcessExists = origExists
			chromiumLocalHostname = origHost
		})

		dir := t.TempDir()
		require.NoError(t, os.Symlink("localbox-999999", filepath.Join(dir, "SingletonLock")))
		require.NoError(t, os.Symlink("/tmp/sock", filepath.Join(dir, "SingletonSocket")))
		require.NoError(t, os.Symlink("cookie", filepath.Join(dir, "SingletonCookie")))

		require.NoError(t, CleanStaleChromiumSingletons(dir))
		assert.NoFileExists(t, filepath.Join(dir, "SingletonLock"))
		assert.NoFileExists(t, filepath.Join(dir, "SingletonSocket"))
		assert.NoFileExists(t, filepath.Join(dir, "SingletonCookie"))

		// Live local PID must be preserved.
		require.NoError(t, os.Symlink("localbox-12345", filepath.Join(dir, "SingletonLock")))
		require.NoError(t, CleanStaleChromiumSingletons(dir))
		assert.FileExists(t, filepath.Join(dir, "SingletonLock"))
		require.NoError(t, os.Remove(filepath.Join(dir, "SingletonLock")))

		// Foreign host marker must be preserved even when PID is absent locally.
		require.NoError(t, os.Symlink("otherbox-999999", filepath.Join(dir, "SingletonLock")))
		require.NoError(t, CleanStaleChromiumSingletons(dir))
		assert.FileExists(t, filepath.Join(dir, "SingletonLock"))
		require.NoError(t, os.Remove(filepath.Join(dir, "SingletonLock")))

		// Corrupt 64-bit overflow PID (4294967296 -> narrows to 0 on 32-bit pid_t) must be preserved, never probed.
		require.NoError(t, os.Symlink("localbox-4294967296", filepath.Join(dir, "SingletonLock")))
		require.NoError(t, CleanStaleChromiumSingletons(dir))
		assert.FileExists(t, filepath.Join(dir, "SingletonLock"))
	})

	t.Run("processExists detects current process and rejects non-positive or overflow PIDs", func(t *testing.T) {
		assert.True(t, processExists(os.Getpid()))
		assert.False(t, processExists(0))
		assert.False(t, processExists(-1))
		assert.False(t, processExists(1<<32))
	})
}
