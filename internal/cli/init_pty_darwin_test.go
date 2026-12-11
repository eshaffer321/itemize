//go:build darwin

package cli

import (
	"os"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func openTestPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	require.NoError(t, err)

	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, master.Fd(), unix.TIOCPTYGRANT, 0); errno != 0 {
		_ = master.Close()
		t.Fatalf("TIOCPTYGRANT failed: %v", errno)
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, master.Fd(), unix.TIOCPTYUNLK, 0); errno != 0 {
		_ = master.Close()
		t.Fatalf("TIOCPTYUNLK failed: %v", errno)
	}
	var nameBuf [128]byte
	//nolint:gosec // Darwin TIOCPTYGNAME writes a NUL-terminated slave path into caller buffer.
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, master.Fd(), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		_ = master.Close()
		t.Fatalf("TIOCPTYGNAME failed: %v", errno)
	}
	slavePath := unix.ByteSliceToString(nameBuf[:])
	slave, err = os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = slave.Close()
		_ = master.Close()
	})
	return master, slave
}
