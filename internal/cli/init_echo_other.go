//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !linux

package cli

func disableTerminalEcho(int) {}
