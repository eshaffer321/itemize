//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !linux

package cli

import (
	"context"

	"golang.org/x/term"
)

var (
	platformGetState     = term.GetState
	platformRestore      = term.Restore
	platformReadPassword = term.ReadPassword
)

func readTerminalSecretPlatform(ctx context.Context, fd int, writePrompt func()) (string, error) {
	return readTerminalSecretFallback(
		ctx,
		writePrompt,
		func() (*term.State, error) { return platformGetState(fd) },
		func(s *term.State) error { return platformRestore(fd, s) },
		func() ([]byte, error) { return platformReadPassword(fd) },
	)
}
