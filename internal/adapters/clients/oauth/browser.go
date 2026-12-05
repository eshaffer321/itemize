package oauth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const browserLaunchGracePeriod = 300 * time.Millisecond

// ErrBrowserLaunchUnconfirmed indicates the OS browser launcher stayed alive
// past the startup grace period, so whether a window actually opened is unknown.
var ErrBrowserLaunchUnconfirmed = errors.New("browser launcher did not exit within grace period")

type cmdRunner func(ctx context.Context, name string, args ...string) error

// OpenBrowser validates that targetURL is https:// or a loopback http:// URL,
// then opens it with the OS default browser launcher.
func OpenBrowser(ctx context.Context, targetURL string) error {
	return openBrowserWithRunner(ctx, targetURL, runtime.GOOS, defaultCmdRunner)
}

func openBrowserWithRunner(ctx context.Context, targetURL, goos string, run cmdRunner) error {
	cleaned, err := validateBrowserURL(targetURL)
	if err != nil {
		return err
	}
	var cmdName string
	var args []string
	switch goos {
	case "darwin":
		cmdName = "open"
		args = []string{cleaned}
	case "linux":
		cmdName = "xdg-open"
		args = []string{cleaned}
	case "windows":
		cmdName = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", cleaned}
	default:
		return fmt.Errorf("unsupported operating system %q for opening browser", goos)
	}
	return run(ctx, cmdName, args...)
}

func defaultCmdRunner(ctx context.Context, name string, args ...string) error {
	return defaultCmdRunnerWithGrace(ctx, browserLaunchGracePeriod, name, args...)
}

func defaultCmdRunnerWithGrace(ctx context.Context, grace time.Duration, name string, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case waitErr := <-done:
		return waitErr
	case <-timer.C:
		return ErrBrowserLaunchUnconfirmed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func validateBrowserURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("browser URL cannot be empty")
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '"' || r == '\\' {
			return "", fmt.Errorf("browser URL contains disallowed character")
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" || strings.TrimSpace(u.Hostname()) == "" {
		return "", fmt.Errorf("invalid browser URL")
	}
	if u.User != nil {
		return "", fmt.Errorf("refusing browser URL with embedded userinfo")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return trimmed, nil
	case "http":
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if host == "localhost" {
			return trimmed, nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return trimmed, nil
		}
		return "", fmt.Errorf("refusing to open non-loopback http:// URL in browser")
	default:
		return "", fmt.Errorf("refusing to open URL with scheme %q in browser", u.Scheme)
	}
}
