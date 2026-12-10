//go:build windows

package procguard

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	lockFileFailImmediately = 0x00000001
	lockFileExclusiveLock   = 0x00000002
	errorLockViolation      = syscall.Errno(33)
)

var (
	modKernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modKernel32.NewProc("LockFileEx")
	procUnlockFileEx = modKernel32.NewProc("UnlockFileEx")
)

func openLockFile(lockPath string) (*os.File, error) {
	if info, err := os.Lstat(lockPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink lock file %s", lockPath)
	}
	return os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
}

// LockFile acquires a blocking exclusive lock on byte 0 of f, preserving
// cross-version lock compatibility with older Windows itemize processes.
func LockFile(f *os.File) error {
	return lockFileWindows(f, lockFileExclusiveLock)
}

// TryLockFile attempts to acquire an exclusive lock on byte 0 of f without
// blocking. It returns ErrLocked if another handle holds the lock.
func TryLockFile(f *os.File) error {
	return lockFileWindows(f, lockFileExclusiveLock|lockFileFailImmediately)
}

func lockFileWindows(f *os.File, flags uint32) error {
	var ov syscall.Overlapped
	r1, _, e1 := procLockFileEx.Call(
		f.Fd(),
		uintptr(flags),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ov)),
	)
	if r1 == 0 {
		if flags&lockFileFailImmediately != 0 && e1 == errorLockViolation {
			return ErrLocked
		}
		return e1
	}
	return nil
}

// UnlockFile releases the lock held on byte 0 of f.
func UnlockFile(f *os.File) error {
	var ov syscall.Overlapped
	r1, _, e1 := procUnlockFileEx.Call(
		f.Fd(),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ov)),
	)
	if r1 == 0 {
		return e1
	}
	return nil
}
