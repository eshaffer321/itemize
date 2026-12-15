//go:build windows

package connect

import (
	"os"
)

// openRegularNoFollow delegates to the portable Lstat + SameFile verification
// helper on Windows where POSIX O_NOFOLLOW is unavailable.
func openRegularNoFollow(path string) (*os.File, os.FileInfo, error) {
	return openRegularVerifySameFile(path)
}
