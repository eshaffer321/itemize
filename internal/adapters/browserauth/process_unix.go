//go:build !windows

package browserauth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

var chromiumProcessExists = processExists

// CleanStaleChromiumSingletons removes dead Chromium Singleton* lock markers
// left behind in a persistent profile directory after an unclean browser exit.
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
	if dash == -1 || dash == len(target)-1 {
		return nil
	}
	pid, err := strconv.Atoi(target[dash+1:])
	if err != nil {
		return nil
	}
	if chromiumProcessExists(pid) {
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
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func terminateProcessGroup(pid int, sig syscall.Signal) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, sig)
}
