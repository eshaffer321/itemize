//go:build windows

package cli

import (
	"context"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

const connectPasteEOFHint = "Ctrl-Z then Enter"

func readConnectPasteInput(
	ctx context.Context,
	in io.Reader,
	isTTY bool,
	maxBytes int,
	writePrompt func(),
) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	if f, ok := in.(*os.File); ok && isTTY && term.IsTerminal(int(f.Fd())) {
		h := windows.Handle(f.Fd())
		var origMode uint32
		if err := windows.GetConsoleMode(h, &origMode); err == nil {
			nextMode := (origMode &^ windows.ENABLE_ECHO_INPUT) | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT
			if setErr := windows.SetConsoleMode(h, nextMode); setErr != nil {
				return "", setErr
			}
			defer func() {
				_ = windows.SetConsoleMode(h, origMode)
			}()
		}
	}

	if isTTY && writePrompt != nil {
		writePrompt()
	}

	type readResult struct {
		data []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(in, int64(maxBytes)+1))
		ch <- readResult{data: data, err: err}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return "", res.err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if len(res.data) > maxBytes {
			return "", fmt.Errorf("pasted input exceeds %d bytes", maxBytes)
		}
		return string(res.data), nil
	}
}
