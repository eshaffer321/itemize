//go:build !windows

package browserauth

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

var (
	chromiumProcessExists = processExists
	chromiumLocalHostname = os.Hostname
)

// CleanStaleChromiumSingletons removes dead Chromium Singleton* lock markers
// left behind on the local host in a persistent profile directory after an
// unclean browser exit. Markers owned by another host (or with an unverified
// hostname or invalid PID) are preserved for Chromium's own host-aware recovery.
func CleanStaleChromiumSingletons(profileDir string) error {
	lockPath := filepath.Join(profileDir, "SingletonLock")
	target, err := os.Readlink(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
			return nil
		}
		return fmt.Errorf("inspect Chromium profile lock: %w", err)
	}

	dash := strings.LastIndex(target, "-")
	if dash <= 0 || dash == len(target)-1 {
		return nil
	}
	lockHost := target[:dash]
	localHost, hostErr := chromiumLocalHostname()
	if hostErr != nil || localHost == "" || lockHost != localHost {
		// Preserve markers owned by another host (e.g. shared network profile)
		// or when hostname cannot be verified.
		return nil
	}
	pid64, err := strconv.ParseInt(target[dash+1:], 10, 64)
	if err != nil || pid64 <= 0 || pid64 > math.MaxInt32 {
		return nil
	}
	if chromiumProcessExists(int(pid64)) {
		return nil
	}

	for _, name := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		path := filepath.Join(profileDir, name)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale Chromium profile marker %q: %w", path, err)
		}
	}
	return nil
}

func processExists(pid int) bool {
	if pid <= 0 || pid > math.MaxInt32 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func processGroupExists(pid int) bool {
	if pid <= 0 || pid > math.MaxInt32 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func terminateProcessGroup(pid int, sig syscall.Signal) {
	if pid <= 0 || pid > math.MaxInt32 {
		return
	}
	_ = syscall.Kill(-pid, sig)
}
