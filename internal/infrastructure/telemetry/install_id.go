package telemetry

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

const (
	installIDEnvVar   = "ITEMIZE_TELEMETRY_ID_FILE"
	installIDFilename = "telemetry_id"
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
// published, and falls back to an ephemeral UUID if disk access fails.
func loadOrCreateInstallID() string {
	path, err := DefaultInstallIDPath()
	if err != nil {
		return uuid.NewString()
	}

	data, readErr := os.ReadFile(path)
	if readErr == nil {
		if id := parseAnonymousUUID(string(data)); id != "" {
			return id
		}
		// Existing file is corrupt; replace atomically.
		id := uuid.NewString()
		_ = writeInstallIDReplace(path, id)
		return id
	}

	id := uuid.NewString()
	if !errors.Is(readErr, os.ErrNotExist) {
		return id
	}

	published, err := publishInstallIDExclusive(path, id)
	if err == nil && published != "" {
		return published
	}
	return id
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
		if data, err := os.ReadFile(path); err == nil {
			if existing := parseAnonymousUUID(string(data)); existing != "" {
				return existing, nil
			}
		}
		// Concurrent winner left invalid content; fall through to atomic replace.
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
