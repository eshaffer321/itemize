// Package procguard provides cross-process advisory file locks keyed by SQLite
// database path so overlapping CLI, cron, undo, and `itemize serve` processes
// cannot mutate Monarch transactions or local SQLite state concurrently.
package procguard

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ErrLocked indicates another itemize process holds the exclusive database lock.
var ErrLocked = errors.New("another itemize process is already running")

const maxHolderBytes = 4096

// Holder identifies the process currently holding the database lock.
type Holder struct {
	PID       int       `json:"pid,omitempty"`
	Operation string    `json:"operation,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
}

// LockedError is returned by TryAcquire when another process holds the lock
// for the same database. errors.Is(err, ErrLocked) is always true.
type LockedError struct {
	LockPath string
	Holder   Holder
}

func (e *LockedError) Error() string {
	var details []string
	if op := strings.TrimSpace(e.Holder.Operation); op != "" {
		details = append(details, op)
	}
	if e.Holder.PID > 0 {
		details = append(details, fmt.Sprintf("pid %d", e.Holder.PID))
	}
	if len(details) > 0 {
		return fmt.Sprintf("%s (%s); wait for it to finish and try again", ErrLocked, strings.Join(details, ", "))
	}
	return fmt.Sprintf("%s; wait for it to finish and try again", ErrLocked)
}

func (e *LockedError) Unwrap() error {
	return ErrLocked
}

// Guard represents a held cross-process database lock. Release is safe to call
// multiple times or on a nil receiver.
type Guard struct {
	once     sync.Once
	file     *os.File
	lockPath string
}

// Release unlocks and closes the lock file. The lock file is left on disk so
// concurrent openers always lock the same inode rather than racing on unlink.
func (g *Guard) Release() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		if g.file == nil {
			return
		}
		_ = g.file.Truncate(0)
		_, _ = g.file.Seek(0, io.SeekStart)
		_ = UnlockFile(g.file)
		_ = g.file.Close()
		g.file = nil
	})
}

// LockPathForDatabase resolves the canonical lock file path for a SQLite path
// or file: URI. It returns ok=false for empty or in-memory SQLite databases.
func LockPathForDatabase(dbPath string) (string, bool, error) {
	return lockPathForDatabase(dbPath, runtime.GOOS)
}

func lockPathForDatabase(dbPath, goos string) (string, bool, error) {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" || strings.EqualFold(trimmed, ":memory:") {
		return "", false, nil
	}

	isFileURI := len(trimmed) >= len("file:") && strings.EqualFold(trimmed[:len("file:")], "file:")
	if isFileURI {
		// SQLite ignores URI fragments (#...) on file: URIs, whereas '#' is a
		// literal filename character on plain paths.
		trimmed, _, _ = strings.Cut(trimmed, "#")
	}

	base, query, hasQuery := strings.Cut(trimmed, "?")
	if hasQuery {
		if vals, err := url.ParseQuery(query); err == nil && strings.EqualFold(vals.Get("mode"), "memory") {
			return "", false, nil
		}
	}

	if isFileURI {
		raw := base[len("file:"):]
		if raw == "" || strings.EqualFold(raw, ":memory:") {
			return "", false, nil
		}
		if strings.HasPrefix(raw, "//") {
			u, err := url.Parse(base)
			if err != nil {
				return "", false, fmt.Errorf("parse database URI %q: %w", dbPath, err)
			}
			base = u.Path
		} else if unescaped, err := url.PathUnescape(raw); err == nil {
			base = unescaped
		} else {
			base = raw
		}
		if goos == "windows" && len(base) >= 3 && base[0] == '/' && isASCIIAlpha(base[1]) && base[2] == ':' {
			base = base[1:]
		}
	}

	base = strings.TrimSpace(base)
	if base == "" || strings.EqualFold(base, ":memory:") {
		return "", false, nil
	}

	absDB, err := filepath.Abs(filepath.Clean(base))
	if err != nil {
		return "", false, fmt.Errorf("resolve database path %q: %w", dbPath, err)
	}
	resolvedDB := resolveTargetPath(absDB)
	return resolvedDB + ".lock", true, nil
}

// resolveTargetPath canonicalizes symlinks in absPath so a symlinked DB file
// (or a new DB file under a symlinked directory) maps to the same lock file as
// the real database path.
func resolveTargetPath(absPath string) string {
	cur := absPath
	for depth := 0; depth < 40; depth++ {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return resolved
		}
		// Handle a dangling symlink at the leaf (e.g., alias.db -> real.db before
		// real.db has been created).
		info, lstatErr := os.Lstat(cur)
		if lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, readErr := os.Readlink(cur)
			if readErr != nil {
				break
			}
			if !filepath.IsAbs(target) {
				baseDir := filepath.Dir(cur)
				if resolvedDir, dirErr := filepath.EvalSymlinks(baseDir); dirErr == nil {
					baseDir = resolvedDir
				}
				target = filepath.Join(baseDir, target)
			}
			cur = filepath.Clean(target)
			continue
		}
		break
	}

	// File does not exist yet: resolve the deepest existing ancestor directory
	// and re-attach the missing suffix components.
	var suffix []string
	dir := cur
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return cur
		}
		suffix = append(suffix, filepath.Base(dir))
		dir = parent
		if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
			parts := make([]string, 0, 1+len(suffix))
			parts = append(parts, resolvedDir)
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			return filepath.Join(parts...)
		}
	}
}

// TryAcquire acquires a non-blocking exclusive cross-process lock for dbPath.
// Empty and in-memory SQLite paths return a no-op Guard. When another process
// already holds the lock, TryAcquire returns a *LockedError wrapping ErrLocked.
func TryAcquire(dbPath, operation string) (*Guard, error) {
	lockPath, ok, err := LockPathForDatabase(dbPath)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &Guard{}, nil
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open database lock file %s: %w", lockPath, err)
	}

	if err := TryLockFile(f); err != nil {
		if errors.Is(err, ErrLocked) {
			holder := readHolderMetadata(f)
			_ = f.Close()
			return nil, &LockedError{
				LockPath: lockPath,
				Holder:   holder,
			}
		}
		_ = f.Close()
		return nil, fmt.Errorf("lock database file %s: %w", lockPath, err)
	}

	writeHolderMetadata(f, Holder{
		PID:       os.Getpid(),
		Operation: strings.TrimSpace(operation),
		StartedAt: time.Now().UTC(),
	})

	return &Guard{
		file:     f,
		lockPath: lockPath,
	}, nil
}

func writeHolderMetadata(f *os.File, holder Holder) {
	data, err := json.Marshal(holder)
	if err != nil {
		return
	}
	if err := f.Truncate(0); err == nil {
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			_, _ = f.Write(append(data, '\n'))
		}
	}
}

func readHolderMetadata(f *os.File) Holder {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return Holder{}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxHolderBytes))
	if err != nil || len(data) == 0 {
		return Holder{}
	}
	var holder Holder
	if err := json.Unmarshal(data, &holder); err != nil {
		return Holder{}
	}
	return holder
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
