// Package procguard provides cross-process advisory file locks for SQLite
// databases and local state/config files so overlapping CLI, cron, undo, and
// `itemize serve` processes cannot mutate shared local state concurrently.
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

const (
	// holderMetadataOffset leaves byte 0 reserved for the Windows LockFileEx
	// byte-range lock so contending processes can read holder metadata starting
	// at byte 1 without hitting ERROR_LOCK_VIOLATION.
	holderMetadataOffset = 1
	maxHolderBytes       = 4096
	maxSymlinkDepth      = 40
)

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
	once sync.Once
	file *os.File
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
	if trimmed == "" || trimmed == ":memory:" {
		return "", false, nil
	}

	isFileURI := len(trimmed) >= len("file:") && strings.EqualFold(trimmed[:len("file:")], "file:")
	if isFileURI {
		// SQLite ignores URI fragments (#...) on file: URIs, whereas '#' is a
		// literal filename character on plain paths.
		trimmed, _, _ = strings.Cut(trimmed, "#")
	}

	base, query, hasQuery := strings.Cut(trimmed, "?")
	if isFileURI && hasQuery {
		if vals, err := url.ParseQuery(query); err == nil && strings.EqualFold(vals.Get("mode"), "memory") {
			return "", false, nil
		}
	}

	if isFileURI {
		raw := base[len("file:"):]
		if raw == "" || raw == ":memory:" {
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
	if base == "" || base == ":memory:" {
		return "", false, nil
	}

	rawAbs := base
	if !filepath.IsAbs(base) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false, fmt.Errorf("resolve working directory for %q: %w", dbPath, err)
		}
		rawAbs = cwd + string(filepath.Separator) + base
	}
	resolvedDB := resolveTargetPath(rawAbs, 0)
	return resolvedDB + ".lock", true, nil
}

// resolveTargetPath resolves symlinks component-by-component before collapsing
// ".." segments so paths like root/link/../db.sqlite resolve to the exact file
// SQLite opens, including when the database file does not exist yet.
func resolveTargetPath(rawAbs string, depth int) string {
	if depth >= maxSymlinkDepth {
		return filepath.Clean(rawAbs)
	}
	if resolved, err := filepath.EvalSymlinks(rawAbs); err == nil {
		return resolved
	}

	vol := filepath.VolumeName(rawAbs)
	rest := rawAbs[len(vol):]
	cur := vol
	if len(rest) > 0 && os.IsPathSeparator(rest[0]) {
		cur += string(filepath.Separator)
	}
	if cur != "" {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			cur = resolved
		}
	}

	segments := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '/' || r == filepath.Separator
	})
	for i, seg := range segments {
		if seg == "." {
			continue
		}
		if seg == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, seg)
		if resolved, err := filepath.EvalSymlinks(next); err == nil {
			cur = resolved
			continue
		}
		if info, lstatErr := os.Lstat(next); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			if target, readErr := os.Readlink(next); readErr == nil {
				if !filepath.IsAbs(target) {
					target = cur + string(filepath.Separator) + target
				}
				if i+1 < len(segments) {
					target = target + string(filepath.Separator) + strings.Join(segments[i+1:], string(filepath.Separator))
				}
				return resolveTargetPath(target, depth+1)
			}
		}
		cur = next
	}
	return filepath.Clean(cur)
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
	if dir := filepath.Dir(lockPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create lock directory %s: %w", dir, err)
		}
	}
	return TryAcquireLiteral(lockPath, operation)
}

var pathLocks sync.Map

// PathMutex returns a process-wide mutex keyed by filepath.Clean(path) so
// concurrent goroutines accessing the same file coordinate before taking
// cross-process advisory locks.
func PathMutex(path string) *sync.Mutex {
	clean := filepath.Clean(path)
	if existing, ok := pathLocks.Load(clean); ok {
		return existing.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := pathLocks.LoadOrStore(clean, mu)
	return actual.(*sync.Mutex)
}

// LockSidecar acquires a blocking exclusive cross-process advisory lock on
// filepath.Clean(path)+".lock". When mkdir is non-nil it is called to ensure
// the lock file's parent directory exists; otherwise os.MkdirAll(dir, 0o755)
// is used. The returned unlock function is safe to call more than once.
func LockSidecar(path string, mkdir func(dir string) error) (func(), error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("lock target path cannot be empty")
	}
	lockPath := filepath.Clean(trimmed) + ".lock"
	dir := filepath.Dir(lockPath)
	if mkdir != nil {
		if err := mkdir(dir); err != nil {
			return nil, fmt.Errorf("create lock directory %s: %w", dir, err)
		}
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create lock directory %s: %w", dir, err)
	}
	f, err := openRegularLockFile(lockPath)
	if err != nil {
		return nil, err
	}
	if err := LockFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock file %s: %w", lockPath, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = UnlockFile(f)
			_ = f.Close()
		})
	}, nil
}

// LockPath acquires PathMutex(path) followed by LockSidecar(path, mkdir),
// serializing goroutines in the current process and competing processes on the
// same host. Unlock releases the file lock before unlocking the in-process mutex.
func LockPath(path string, mkdir func(dir string) error) (func(), error) {
	mu := PathMutex(path)
	mu.Lock()
	unlockFile, err := LockSidecar(path, mkdir)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			unlockFile()
			mu.Unlock()
		})
	}, nil
}

func openRegularLockFile(cleanPath string) (*os.File, error) {
	f, err := openLockFile(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", cleanPath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat lock file %s: %w", cleanPath, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("lock path %s is not a regular file", cleanPath)
	}
	return f, nil
}

// TryAcquireLiteral acquires a non-blocking exclusive cross-process lock at the
// exact literal filesystem path lockPath without SQLite URI/query parsing.
func TryAcquireLiteral(lockPath, operation string) (*Guard, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(lockPath))
	if cleanPath == "" || cleanPath == "." {
		return &Guard{}, nil
	}
	f, err := openRegularLockFile(cleanPath)
	if err != nil {
		return nil, err
	}

	if err := TryLockFile(f); err != nil {
		if errors.Is(err, ErrLocked) {
			holder := readHolderMetadata(f)
			_ = f.Close()
			return nil, &LockedError{
				LockPath: cleanPath,
				Holder:   holder,
			}
		}
		_ = f.Close()
		return nil, fmt.Errorf("lock file %s: %w", cleanPath, err)
	}

	writeHolderMetadata(f, Holder{
		PID:       os.Getpid(),
		Operation: strings.TrimSpace(operation),
		StartedAt: time.Now().UTC(),
	})

	return &Guard{file: f}, nil
}

func writeHolderMetadata(f *os.File, holder Holder) {
	data, err := json.Marshal(holder)
	if err != nil {
		return
	}
	buf := make([]byte, 0, holderMetadataOffset+len(data)+1)
	buf = append(buf, '\n')
	buf = append(buf, data...)
	buf = append(buf, '\n')
	if err := f.Truncate(0); err == nil {
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			_, _ = f.Write(buf)
		}
	}
}

func readHolderMetadata(f *os.File) Holder {
	data, err := io.ReadAll(io.NewSectionReader(f, holderMetadataOffset, maxHolderBytes))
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
