//go:build darwin || dragonfly || freebsd || netbsd || openbsd || linux

package cli

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const connectPasteEOFHint = "Ctrl-D"

// readConnectPasteInput reads bounded pasted credential input (raw Cookie header
// or multiline DevTools cURL) with context cancellation/deadline enforcement.
// When reading from a real terminal, ECHO is disabled before printing the prompt
// (mitigating CWE-549) while keeping canonical/multiline input and Ctrl-D EOF,
// and original terminal settings are restored on every exit path.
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

	if f, ok := in.(*os.File); ok {
		rawFD := f.Fd()
		if rawFD > uintptr(math.MaxInt32) {
			return "", io.ErrUnexpectedEOF
		}
		fd := int(rawFD)
		if isTTY && term.IsTerminal(fd) {
			restore, err := disableTerminalEcho(fd)
			if err != nil {
				return "", err
			}
			defer restore()
		}
		if isTTY && writePrompt != nil {
			writePrompt()
		}
		raw, err := readPasteFD(ctx, fd, maxBytes)
		if err != nil {
			return "", err
		}
		if len(raw) > maxBytes {
			return "", fmt.Errorf("pasted input exceeds %d bytes", maxBytes)
		}
		return string(raw), nil
	}

	if isTTY && writePrompt != nil {
		writePrompt()
	}
	return readConnectPasteBounded(ctx, in, maxBytes)
}

// readPasteFD reads bounded chunks from fd using the shared self-pipe poll loop.
func readPasteFD(ctx context.Context, fd int, maxBytes int) ([]byte, error) {
	limit := maxBytes + 1
	var out []byte
	var chunk [4096]byte
	err := pollReadFD(ctx, fd, nil, func(fd int) (bool, error) {
		toRead := len(chunk)
		if rem := limit - len(out); rem < toRead {
			toRead = rem
		}
		n, readErr := unix.Read(fd, chunk[:toRead])
		if readErr == syscall.EINTR || readErr == syscall.EAGAIN {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
		if n == 0 {
			return true, nil
		}
		out = append(out, chunk[:n]...)
		return len(out) >= limit, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
