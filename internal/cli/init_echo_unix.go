//go:build darwin || dragonfly || freebsd || netbsd || openbsd || linux

package cli

import "golang.org/x/sys/unix"

func disableTerminalEcho(fd int) {
	termios, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return
	}
	next := *termios
	next.Lflag &^= unix.ECHO
	next.Lflag |= unix.ICANON | unix.ISIG
	_ = unix.IoctlSetTermios(fd, ioctlWriteTermios, &next)
}
