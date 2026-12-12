//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !linux && !windows

package cli

import (
	"context"
	"io"
)

const connectPasteEOFHint = "Ctrl-D"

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
	if isTTY && writePrompt != nil {
		writePrompt()
	}
	return readConnectPasteBounded(ctx, in, maxBytes)
}
