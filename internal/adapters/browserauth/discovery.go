package browserauth

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	// ErrBrowserNotFound indicates no supported local Chromium-family browser was found.
	ErrBrowserNotFound = errors.New("no supported Chromium browser found")
	// ErrBrowserClosed indicates the browser closed before sign-in completed.
	ErrBrowserClosed = errors.New("browser closed before sign-in completed")
	// ErrBrowserUnsupported indicates guided browser login is unsupported on this OS.
	ErrBrowserUnsupported = errors.New("guided browser connect is not supported on this OS")
)

var macOSBrowserRelativePaths = []string{
	"Google Chrome.app/Contents/MacOS/Google Chrome",
	"Brave Browser.app/Contents/MacOS/Brave Browser",
	"Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
	"Chromium.app/Contents/MacOS/Chromium",
	"Arc.app/Contents/MacOS/Arc",
	"Vivaldi.app/Contents/MacOS/Vivaldi",
}

var linuxBrowserBinaries = []string{
	"google-chrome",
	"google-chrome-stable",
	"chromium",
	"chromium-browser",
	"brave-browser",
	"microsoft-edge",
	"vivaldi",
	"vivaldi-stable",
}

// FindChromium locates an installed Chromium-family browser binary.
// When explicit is non-empty, it validates that path or looks it up on PATH.
func FindChromium(explicit string) (string, error) {
	homeDir, _ := os.UserHomeDir()
	return findChromiumWith(runtime.GOOS, explicit, homeDir, isExecutableFile, exec.LookPath)
}

// ExpandUserPath resolves a leading ~/ prefix against the user's home directory
// and returns an absolute path.
func ExpandUserPath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[2:])
	}
	return filepath.Abs(path)
}

func expandUserPathWithHome(path, homeDir string) string {
	if strings.HasPrefix(path, "~/") && homeDir != "" {
		return filepath.Join(homeDir, path[2:])
	}
	return path
}

func findChromiumWith(
	goos, explicit, homeDir string,
	isExec func(string) bool,
	lookPath func(string) (string, error),
) (string, error) {
	if goos == "windows" {
		return "", ErrBrowserUnsupported
	}

	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		// Bare binary names must resolve strictly via PATH (preventing CWE-426/427
		// CWD binary hijacking and preserving Go's exec.ErrDot protection).
		if !strings.ContainsAny(trimmed, `/\`) {
			if resolved, err := lookPath(trimmed); err == nil && resolved != "" {
				return resolved, nil
			}
			return "", fmt.Errorf("%w: %q is not an executable browser binary on PATH", ErrBrowserNotFound, trimmed)
		}
		candidate := expandUserPathWithHome(trimmed, homeDir)
		if isExec(candidate) {
			if abs, err := filepath.Abs(candidate); err == nil {
				return abs, nil
			}
			return candidate, nil
		}
		return "", fmt.Errorf("%w: %q is not an executable browser binary", ErrBrowserNotFound, trimmed)
	}

	switch goos {
	case "darwin":
		for _, rel := range macOSBrowserRelativePaths {
			p := filepath.Join("/Applications", rel)
			if isExec(p) {
				return p, nil
			}
		}
		if homeDir != "" {
			for _, rel := range macOSBrowserRelativePaths {
				p := filepath.Join(homeDir, "Applications", rel)
				if isExec(p) {
					return p, nil
				}
			}
		}
	case "linux":
		for _, name := range linuxBrowserBinaries {
			if resolved, err := lookPath(name); err == nil && resolved != "" {
				return resolved, nil
			}
		}
	}

	return "", fmt.Errorf("%w (install Google Chrome, Brave, Edge, or Chromium, or pass -browser <path>)", ErrBrowserNotFound)
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}
