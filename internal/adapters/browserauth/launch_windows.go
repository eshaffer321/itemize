//go:build windows

package browserauth

import "context"

// Launch returns ErrBrowserUnsupported on Windows rather than opening an
// unauthenticated loopback TCP debugging port (CWE-306).
func Launch(_ context.Context, _ LaunchOptions) (*Session, error) {
	return nil, ErrBrowserUnsupported
}
