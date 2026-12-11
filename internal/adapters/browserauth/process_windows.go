//go:build windows

package browserauth

// CleanStaleChromiumSingletons is a no-op on Windows where Chromium uses named
// OS synchronization objects rather than POSIX Singleton* symlinks.
func CleanStaleChromiumSingletons(_ string) error {
	return nil
}
