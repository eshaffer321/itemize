//go:build windows

package browserauth

import (
	"context"
	"time"
)

// Launch returns ErrBrowserUnsupported on Windows rather than opening an
// unauthenticated loopback TCP debugging port (CWE-306).
func Launch(_ context.Context, _ LaunchOptions) (*Session, error) {
	return nil, ErrBrowserUnsupported
}

func closeBrowserContext(grace time.Duration) (context.Context, context.CancelFunc) {
	timeout := min(time.Second, grace)
	if timeout <= 0 {
		timeout = time.Second
	}
	return context.WithTimeout(context.Background(), timeout)
}
