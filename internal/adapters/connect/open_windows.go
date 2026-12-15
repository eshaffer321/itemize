//go:build windows

package connect

import (
	"os"
)

// openRegularNoFollow opens path for reading while rejecting leaf symlinks and
// non-regular files and verifying the opened handle matches the Lstat identity.
func openRegularNoFollow(path string) (*os.File, os.FileInfo, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errFileSymlink
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, errFileNonRegular
	}

	// #nosec G304 -- opens a local credential snapshot verified via Lstat and SameFile.
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !finfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errFileNonRegular
	}
	if !os.SameFile(linfo, finfo) {
		_ = f.Close()
		return nil, nil, errFileSymlink
	}
	return f, finfo, nil
}
