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
			oldState, stateErr := term.GetState(fd)
			if termios, err := unix.IoctlGetTermios(fd, ioctlReadTermios); err == nil {
				next := *termios
				next.Lflag &^= unix.ECHO
				next.Lflag |= unix.ICANON | unix.ISIG
				next.Iflag |= unix.ICRNL
				if setErr := unix.IoctlSetTermios(fd, ioctlWriteTermios, &next); setErr != nil {
					if stateErr == nil {
						_ = term.Restore(fd, oldState)
					}
					return "", setErr
				}
			}
			if stateErr == nil {
				defer func() {
					_ = term.Restore(fd, oldState)
				}()
			}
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
	raw, err := io.ReadAll(io.LimitReader(in, int64(maxBytes)+1))
	if err != nil {
		return "", err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if len(raw) > maxBytes {
		return "", fmt.Errorf("pasted input exceeds %d bytes", maxBytes)
	}
	return string(raw), nil
}

// readPasteFD polls fd alongside a ctx-triggered self-pipe so deadline/SIGINT
// wakes immediately without leaking a blocked reader goroutine.
func readPasteFD(ctx context.Context, fd int, maxBytes int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stopWatch := context.AfterFunc(ctx, func() {
		_ = wPipe.Close()
	})
	defer func() {
		stopWatch()
		_ = rPipe.Close()
		_ = wPipe.Close()
	}()

	pipeFD := rPipe.Fd()
	if pipeFD > uintptr(math.MaxInt32) || fd > math.MaxInt32 {
		return nil, io.ErrUnexpectedEOF
	}
	pollFds := []unix.PollFd{
		{Fd: int32(fd), Events: unix.POLLIN},
		{Fd: int32(pipeFD), Events: unix.POLLIN},
	}

	limit := maxBytes + 1
	var out []byte
	var chunk [4096]byte
	for len(out) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			_, pErr := unix.Poll(pollFds, -1)
			if pErr == syscall.EINTR {
				continue
			}
			if pErr != nil {
				return nil, pErr
			}
			break
		}
		if pollFds[1].Revents != 0 || ctx.Err() != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, context.Canceled
		}

		toRead := len(chunk)
		if rem := limit - len(out); rem < toRead {
			toRead = rem
		}
		n, readErr := unix.Read(fd, chunk[:toRead])
		if readErr == syscall.EINTR || readErr == syscall.EAGAIN {
			continue
		}
		if readErr != nil {
			return nil, readErr
		}
		if n == 0 {
			return out, nil
		}
		out = append(out, chunk[:n]...)
	}
	return out, nil
}
