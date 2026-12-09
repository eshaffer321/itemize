package telemetry

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

const (
	installIDEnvVar      = "ITEMIZE_TELEMETRY_ID_FILE"
	installIDFilename    = "telemetry_id"
	maxInstallIDFileSize = 64 // UUIDv4 is 36 bytes plus optional newline/whitespace
)

// DefaultInstallIDPath returns the path used to persist the anonymous install
// ID (~/.itemize/telemetry_id, or ITEMIZE_TELEMETRY_ID_FILE when set).
func DefaultInstallIDPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv(installIDEnvVar)); override != "" {
		return override, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".itemize", installIDFilename), nil
}

// loadOrCreateInstallID loads a persistent random UUIDv4 from disk or creates
// one on first enabled telemetry run. It never derives an ID from user, host,
// or account data, coordinates concurrent first-run creation so only one ID is
// published, rejects non-regular files without blocking, and falls back to an
// ephemeral UUID if disk access fails.
func loadOrCreateInstallID() string {
	path, err := DefaultInstallIDPath()
	if err != nil {
		return uuid.NewString()
	}

	existingID, exists, regular := readBoundedInstallID(path)
	if exists {
		if !regular {
			// Non-regular file (e.g. FIFO, directory, symlink) or unreadable:
			// never block startup or overwrite; use an ephemeral UUID.
			return uuid.NewString()
		}
		if existingID != "" {
			return existingID
		}
		// Existing regular file is corrupt; replace atomically.
		id := uuid.NewString()
		_ = writeInstallIDReplace(path, id)
		return id
	}

	id := uuid.NewString()
	published, err := publishInstallIDExclusive(path, id)
	if err == nil && published != "" {
		return published
	}
	return id
}

// readBoundedInstallID checks path with Lstat to ensure it is a regular file
// before opening, and reads at most maxInstallIDFileSize bytes so startup can
// never block on a FIFO or unbounded file.
func readBoundedInstallID(path string) (id string, exists bool, regular bool) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, false
		}
		return "", true, false
	}
	if !info.Mode().IsRegular() {
		return "", true, false
	}

	f, err := os.Open(path)
	if err != nil {
		return "", true, false
	}
	defer func() { _ = f.Close() }()

	buf, err := io.ReadAll(io.LimitReader(f, maxInstallIDFileSize))
	if err != nil {
		return "", true, false
	}
	return parseAnonymousUUID(string(buf)), true, true
}

func parseAnonymousUUID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil {
		return ""
	}
	return parsed.String()
}

// publishInstallIDExclusive writes id to a private temp file and publishes it
// atomically via os.Link so concurrent first-run processes never overwrite the
// winner. When another process wins the race, the winner's persisted UUID is
// read and returned.
func publishInstallIDExclusive(path, id string) (string, error) {
	tmpPath, err := writeInstallIDTemp(path, id)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	linkErr := os.Link(tmpPath, path)
	if linkErr == nil {
		return id, nil
	}
	if errors.Is(linkErr, os.ErrExist) {
		existing, _, regular := readBoundedInstallID(path)
		if existing != "" {
			return existing, nil
		}
		if !regular {
			return id, nil
		}
		// Concurrent winner left invalid content in a regular file; fall through to atomic replace.
	}

	// Fallback for filesystems without hard-link support or corrupt existing file.
	if err := os.Rename(tmpPath, path); err != nil {
		return "", err
	}
	return id, nil
}

func writeInstallIDReplace(path, id string) error {
	tmpPath, err := writeInstallIDTemp(path, id)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func writeInstallIDTemp(path, id string) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(dir, ".telemetry-id-*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	cleanup = false
	return tmpPath, nil
}
