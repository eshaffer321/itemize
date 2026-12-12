//go:build darwin || dragonfly || freebsd || netbsd || openbsd || linux

package cli

import (
	"context"
	"io"
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

var beforeSecretPoll func()

// disableTerminalEcho clears ECHO while preserving canonical/signal input
// and returns a restore callback that reverts the original terminal state.
func disableTerminalEcho(fd int) (func(), error) {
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
			return nil, setErr
		}
	}
	if stateErr != nil {
		return func() {}, nil
	}
	return func() {
		_ = term.Restore(fd, oldState)
	}, nil
}

// pollReadFD polls fd alongside a ctx-triggered self-pipe so cancellation or
// deadline wakes immediately without leaving a blocked reader goroutine,
// invoking step whenever fd is readable until step returns done=true or an error.
func pollReadFD(ctx context.Context, fd int, beforePoll func(), step func(fd int) (done bool, err error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rPipe, wPipe, pipeErr := os.Pipe()
	if pipeErr != nil {
		return pipeErr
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
		return io.ErrUnexpectedEOF
	}
	pollFds := []unix.PollFd{
		{Fd: int32(fd), Events: unix.POLLIN},
		{Fd: int32(pipeFD), Events: unix.POLLIN},
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if beforePoll != nil {
				beforePoll()
			}
			_, pErr := unix.Poll(pollFds, -1)
			if pErr == syscall.EINTR {
				continue
			}
			if pErr != nil {
				return pErr
			}
			break
		}
		if pollFds[1].Revents != 0 || ctx.Err() != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
		done, err := step(fd)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

// readTerminalSecretPlatform disables terminal ECHO synchronously before printing
// the prompt, delegates to readSecretFD for cancellable reads with a single
// terminal-mode owner, and restores the saved state only after the reader returns.
func readTerminalSecretPlatform(ctx context.Context, fd int, writePrompt func()) (string, error) {
	restore, err := disableTerminalEcho(fd)
	if err != nil {
		return "", err
	}
	defer restore()

	if writePrompt != nil {
		writePrompt()
	}

	return readSecretFD(ctx, fd)
}

// readSecretFD polls fd alongside a ctx-triggered self-pipe so cancellation
// wakes immediately without leaving a concurrent reader behind, and treats a
// zero-byte read (Ctrl+D at an empty canonical line) as io.EOF.
func readSecretFD(ctx context.Context, fd int) (string, error) {
	var ret []byte
	var buf [1]byte
	err := pollReadFD(ctx, fd, beforeSecretPoll, func(fd int) (bool, error) {
		n, readErr := unix.Read(fd, buf[:])
		if readErr == syscall.EINTR || readErr == syscall.EAGAIN {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
		if n == 0 {
			if len(ret) > 0 {
				return true, nil
			}
			return false, io.EOF
		}
		switch buf[0] {
		case '\n':
			return true, nil
		case '\r':
			return false, nil
		case '\b':
			if len(ret) > 0 {
				ret = ret[:len(ret)-1]
			}
		default:
			ret = append(ret, buf[0])
		}
		return false, nil
	})
	if err != nil {
		return "", err
	}
	return string(ret), nil
}
