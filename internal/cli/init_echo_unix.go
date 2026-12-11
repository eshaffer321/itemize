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

// readTerminalSecretPlatform disables terminal ECHO synchronously before printing
// the prompt, polls fd alongside a ctx-triggered self-pipe so Ctrl+C cancels
// immediately without a background reader mutating terminal state after return,
// and treats a zero-byte read (Ctrl+D at an empty line) as io.EOF.
func readTerminalSecretPlatform(ctx context.Context, fd int, writePrompt func()) (string, error) {
	oldState, stateErr := term.GetState(fd)
	if termios, err := unix.IoctlGetTermios(fd, ioctlReadTermios); err == nil {
		next := *termios
		next.Lflag &^= unix.ECHO
		next.Lflag |= unix.ICANON | unix.ISIG
		next.Iflag |= unix.ICRNL
		_ = unix.IoctlSetTermios(fd, ioctlWriteTermios, &next)
	}
	if stateErr == nil {
		defer func() {
			_ = term.Restore(fd, oldState)
		}()
	}

	if writePrompt != nil {
		writePrompt()
	}

	rPipe, wPipe, pipeErr := os.Pipe()
	var stopWatch func() bool
	if pipeErr == nil {
		stopWatch = context.AfterFunc(ctx, func() {
			_ = wPipe.Close()
		})
		defer func() {
			stopWatch()
			_ = rPipe.Close()
			_ = wPipe.Close()
		}()
	}

	var ret []byte
	var buf [1]byte
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if pipeErr == nil {
			pipeFD := rPipe.Fd()
			if pipeFD <= uintptr(math.MaxInt32) && fd <= math.MaxInt32 {
				pollFds := []unix.PollFd{
					{Fd: int32(fd), Events: unix.POLLIN},
					{Fd: int32(pipeFD), Events: unix.POLLIN},
				}
				for {
					if err := ctx.Err(); err != nil {
						return "", err
					}
					_, pErr := unix.Poll(pollFds, -1)
					if pErr == syscall.EINTR {
						continue
					}
					if pErr != nil {
						return "", pErr
					}
					break
				}
				if pollFds[1].Revents != 0 || ctx.Err() != nil {
					if err := ctx.Err(); err != nil {
						return "", err
					}
					return "", context.Canceled
				}
			}
		}

		n, readErr := unix.Read(fd, buf[:])
		if readErr == syscall.EINTR || readErr == syscall.EAGAIN {
			continue
		}
		if readErr != nil {
			return "", readErr
		}
		if n == 0 {
			if len(ret) > 0 {
				return string(ret), nil
			}
			return "", io.EOF
		}
		switch buf[0] {
		case '\n':
			return string(ret), nil
		case '\r':
			continue
		case '\b':
			if len(ret) > 0 {
				ret = ret[:len(ret)-1]
			}
		default:
			ret = append(ret, buf[0])
		}
	}
}
