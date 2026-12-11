//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !linux

package cli

import (
	"context"
	"fmt"

	"golang.org/x/term"
)

func readTerminalSecretPlatform(ctx context.Context, fd int, writePrompt func()) (string, error) {
	oldState, stateErr := term.GetState(fd)
	if writePrompt != nil {
		writePrompt()
	}
	type secretResult struct {
		val []byte
		err error
	}
	ch := make(chan secretResult, 1)
	go func() {
		val, err := term.ReadPassword(fd)
		ch <- secretResult{val: val, err: err}
	}()
	select {
	case <-ctx.Done():
		if stateErr == nil {
			_ = term.Restore(fd, oldState)
		}
		return "", ctx.Err()
	case res := <-ch:
		if stateErr == nil {
			_ = term.Restore(fd, oldState)
		}
		if res.err != nil {
			return "", res.err
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("%w", ctx.Err())
		}
		return string(res.val), nil
	}
}
