package cli

import (
	"context"
	"fmt"

	"golang.org/x/term"
)

//nolint:unused // Invoked by init_echo_other.go on non-Unix platforms; exercised directly on Unix by init_test.go.
func readTerminalSecretFallback(
	ctx context.Context,
	writePrompt func(),
	getState func() (*term.State, error),
	restore func(*term.State) error,
	readPassword func() ([]byte, error),
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var (
		oldState *term.State
		stateErr = fmt.Errorf("terminal state unavailable")
	)
	if getState != nil {
		oldState, stateErr = getState()
	}
	if writePrompt != nil {
		writePrompt()
	}
	type secretResult struct {
		val []byte
		err error
	}
	ch := make(chan secretResult, 1)
	go func() {
		val, err := readPassword()
		ch <- secretResult{val: val, err: err}
	}()
	restoreState := func() {
		if stateErr == nil && restore != nil {
			_ = restore(oldState)
		}
	}
	select {
	case <-ctx.Done():
		restoreState()
		return "", ctx.Err()
	case res := <-ch:
		restoreState()
		if res.err != nil {
			return "", res.err
		}
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("%w", err)
		}
		return string(res.val), nil
	}
}
