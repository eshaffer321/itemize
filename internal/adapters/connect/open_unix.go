//go:build !windows

package connect

import (
	"errors"
	"os"
	"syscall"
)

// openRegularNoFollow opens path for reading without following a leaf symlink
// and validates on the opened file handle that it is a regular file.
func openRegularNoFollow(path string) (*os.File, os.FileInfo, error) {
	// #nosec G304 -- opens a local credential snapshot without following leaf symlinks.
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			// Distinguish a leaf symlink (including a symlink swapped away
			// concurrently) from an intermediate directory symlink loop.
			if _, lstatErr := os.Lstat(path); !errors.Is(lstatErr, syscall.ELOOP) {
				return nil, nil, errFileSymlink
			}
		}
		if errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EOPNOTSUPP) {
			// Opening a Unix-domain socket fails with ENXIO (Linux) or
			// EOPNOTSUPP (macOS/BSD) before f.Stat(); classify confirmed
			// sockets consistently as non-regular files.
			if info, lstatErr := os.Lstat(path); lstatErr == nil && info.Mode()&os.ModeSocket != 0 {
				return nil, nil, errFileNonRegular
			}
		}
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}

	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errFileNonRegular
	}
	return f, info, nil
}
