//go:build windows

package procguard

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	lockFileFailImmediately = 0x00000001
	lockFileExclusiveLock   = 0x00000002

	// Lock a single byte well past the small JSON holder header at offset 0 so
	// contending processes on Windows can still read holder metadata without
	// hitting mandatory byte-range ERROR_LOCK_VIOLATION.
	lockByteOffset = 0x40000000

	errorLockViolation = syscall.Errno(33)
)

var (
	modKernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modKernel32.NewProc("LockFileEx")
	procUnlockFileEx = modKernel32.NewProc("UnlockFileEx")
)

// LockFile acquires a blocking exclusive lock on f.
func LockFile(f *os.File) error {
	return lockFileWindows(f, lockFileExclusiveLock)
}

// TryLockFile attempts to acquire an exclusive lock on f without blocking.
// It returns ErrLocked if another handle holds the lock.
func TryLockFile(f *os.File) error {
	return lockFileWindows(f, lockFileExclusiveLock|lockFileFailImmediately)
}

func lockFileWindows(f *os.File, flags uint32) error {
	ov := syscall.Overlapped{Offset: lockByteOffset}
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

// UnlockFile releases the lock held on f.
func UnlockFile(f *os.File) error {
	ov := syscall.Overlapped{Offset: lockByteOffset}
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
