package credentials

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
)

func lockFileCrossProcess(path string) (func(), error) {
	lockPath := filepath.Clean(path) + ".lock"
	dir := filepath.Dir(lockPath)
	if err := mkdirAllDurable(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory %s: %w", dir, err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	if err := procguard.LockFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock file %s: %w", lockPath, err)
	}
	return func() {
		_ = procguard.UnlockFile(f)
		_ = f.Close()
	}, nil
}
